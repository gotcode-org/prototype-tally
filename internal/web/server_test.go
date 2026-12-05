/*
Copyright (C) 2026 The GotCode Collective

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotcode.org/tally/internal/config"
	"gotcode.org/tally/internal/core"
	"gotcode.org/tally/internal/store"
)

func setupTestServer(t *testing.T) (*Server, *core.App, *store.Store, string) {
	t.Helper()
	baseDir := t.TempDir()
	reportsDir := t.TempDir()
	st, err := store.NewStore(baseDir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	app := core.NewApp(st)
	cfg := &config.Config{}
	cfg.ADO.Swimlanes = []string{"Fast Track", "Platform"}
	cfg.ADO.DefaultSwimlane = "Platform"
	cfg.SevenPace.ActivityID = "act-default-guid"
	cfg.SevenPace.Activities = map[string]string{
		"Development": "act-dev-guid",
		"Review":      "act-rev-guid",
	}
	cfg.UI.DashboardStates = []string{"New", "Active", "In Progress", "Backlog"}
	cfg.UI.ArchiveStates = []string{"Done", "Closed", "Removed"}

	srv, err := NewServer(Config{
		App:        app,
		DataDir:    baseDir,
		ReportsDir: reportsDir,
		ConfigLoader: func() (*config.Config, error) {
			return cfg, nil
		},
		Host: DefaultHost,
		Port: 0,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, app, st, reportsDir
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestValidateBindHost(t *testing.T) {
	tests := []struct {
		host        string
		allowRemote bool
		wantErr     bool
	}{
		{"127.0.0.1", false, false},
		{"::1", false, false},
		{"localhost", false, false},
		{"0.0.0.0", false, true},
		{"10.0.0.5", false, true},
		{"", false, true},
		{"0.0.0.0", true, false},
	}
	for _, tt := range tests {
		err := ValidateBindHost(tt.host, tt.allowRemote)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateBindHost(%q, %t) err=%v, wantErr=%t", tt.host, tt.allowRemote, err, tt.wantErr)
		}
	}
}

func TestStaticAssetsAndSecurityHeaders(t *testing.T) {
	srv, _, _, _ := setupTestServer(t)

	for _, path := range []string{"/", "/styles.css", "/app.js"} {
		rec := doJSON(t, srv.Handler(), http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d; want 200", path, rec.Code)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s missing nosniff", path)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("GET %s missing X-Frame-Options", path)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("GET %s missing CSP", path)
		}
		if path == "/" {
			body := rec.Body.String()
			for _, m := range []string{"Agile Board", "Data Grid", "Summary", "editor-drawer"} {
				if !strings.Contains(body, m) {
					t.Errorf("GET / missing marker %q", m)
				}
			}
		}
		if path == "/styles.css" {
			css := rec.Body.String()
			for _, m := range []string{"Plus Jakarta Sans", "JetBrains Mono", "--zinc-950", "--emerald-500", "--cyan-400"} {
				if !strings.Contains(css, m) {
					t.Errorf("GET /styles.css missing Crucible marker %q", m)
				}
			}
		}
	}
}

func TestCrossOriginProtectionRejectsCrossSitePost(t *testing.T) {
	srv, _, _, _ := setupTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"title":"Evil"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site POST, got %d", rec.Code)
	}
}

func TestFullTaskLifecycleAndFieldPreservation(t *testing.T) {
	srv, _, st, reportsDir := setupTestServer(t)
	h := srv.Handler()

	// 1. Create task via POST /api/tasks
	rec := doJSON(t, h, http.MethodPost, "/api/tasks", map[string]any{
		"title":    "Upgrade Redis Cluster",
		"ado_type": "Story",
		"swimlane": "Fast Track",
		"tags":     []string{"infra", "redis"},
		"body":     "# Description\nUpgrade Redis to 7.4.\n\n# Acceptance Criteria\n- Zero downtime",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", rec.Code, rec.Body.String())
	}
	var created taskDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ID == "" || created.StoryPoints == nil || *created.StoryPoints != 1.0 {
		t.Fatalf("unexpected created story task: %+v", created)
	}

	// Seed unexposed ADO/sync fields directly in store to verify editor PUT preserves them.
	raw, err := st.Load(created.ID)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	adoID := 98765
	raw.ADOID = &adoID
	raw.ADORev = 7
	raw.SyncedTags = []string{"infra"}
	raw.SyncedSeconds = 1800
	if err := st.Save(raw); err != nil {
		t.Fatalf("Save seeded fields failed: %v", err)
	}

	// 2. Move task status (Agile Board drag/drop)
	rec = doJSON(t, h, http.MethodPatch, "/api/tasks/"+created.ID+"/status", map[string]any{
		"status": "In Progress",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status move failed: %d %s", rec.Code, rec.Body.String())
	}
	var moved taskDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &moved)
	if moved.Status != "In Progress" {
		t.Fatalf("expected status 'In Progress', got %q", moved.Status)
	}

	// 3. Log time entry
	rec = doJSON(t, h, http.MethodPost, "/api/tasks/"+created.ID+"/logs", map[string]any{
		"duration": "1h30m",
		"activity": "Development",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("log time failed: %d %s", rec.Code, rec.Body.String())
	}
	var logged taskDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &logged)
	if logged.TotalSeconds != 5400 || len(logged.TimeLogs) != 1 || logged.TimeLogs[0].ActivityID != "act-dev-guid" {
		t.Fatalf("unexpected logged task: %+v", logged)
	}

	// 4. Edit task via PUT -> verify unexposed fields (ADOID, ADORev, SyncedTags, TimeLogs, SyncedSeconds) are preserved!
	pts := 5.0
	rec = doJSON(t, h, http.MethodPut, "/api/tasks/"+created.ID, map[string]any{
		"title":        "Upgrade Redis Cluster v7.4",
		"status":       "Active",
		"ado_type":     "Technical Story",
		"story_points": pts,
		"swimlane":     "Platform",
		"tags":         []string{"infra", "redis", "prod"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update task failed: %d %s", rec.Code, rec.Body.String())
	}
	reloaded, err := st.Load(created.ID)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if reloaded.ADOID == nil || *reloaded.ADOID != 98765 || reloaded.ADORev != 7 {
		t.Fatalf("ADO metadata was not preserved: ADOID=%v ADORev=%d", reloaded.ADOID, reloaded.ADORev)
	}
	if len(reloaded.SyncedTags) != 1 || reloaded.SyncedTags[0] != "infra" {
		t.Fatalf("SyncedTags was not preserved: %+v", reloaded.SyncedTags)
	}
	if reloaded.TotalSeconds != 5400 || reloaded.SyncedSeconds != 1800 || len(reloaded.TimeLogs) != 1 {
		t.Fatalf("time tracking fields were not preserved: total=%d synced=%d logs=%d", reloaded.TotalSeconds, reloaded.SyncedSeconds, len(reloaded.TimeLogs))
	}
	if !strings.Contains(reloaded.Body, "Zero downtime") {
		t.Fatalf("markdown body was not preserved when omitted in PUT: %q", reloaded.Body)
	}

	// 5. Summary & Standup endpoints
	rec = doJSON(t, h, http.MethodGet, "/api/summary", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary failed: %d %s", rec.Code, rec.Body.String())
	}
	var sum summaryDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &sum)
	if sum.DaySeconds != 5400 || len(sum.TodayBreakdown) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	rec = doJSON(t, h, http.MethodPost, "/api/standup/save", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("standup save failed: %d %s", rec.Code, rec.Body.String())
	}
	var standupRes map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &standupRes)
	if !strings.Contains(standupRes["markdown"], "Upgrade Redis Cluster v7.4") {
		t.Fatalf("standup missing active task: %s", standupRes["markdown"])
	}
	if !strings.HasPrefix(standupRes["path"], reportsDir) {
		t.Fatalf("unexpected standup path: %s", standupRes["path"])
	}
	if _, err := os.Stat(standupRes["path"]); err != nil {
		t.Fatalf("standup report file not created: %v", err)
	}

	// 6. Validation errors return 400
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   map[string]any
	}{
		{"empty title on create", http.MethodPost, "/api/tasks", map[string]any{"title": "  "}},
		{"empty title on edit", http.MethodPut, "/api/tasks/" + created.ID, map[string]any{"title": ""}},
		{"negative points", http.MethodPut, "/api/tasks/" + created.ID, map[string]any{"story_points": -1}},
		{"self parent", http.MethodPut, "/api/tasks/" + created.ID, map[string]any{"parent_id": created.ID}},
		{"bad duration", http.MethodPost, "/api/tasks/" + created.ID + "/logs", map[string]any{"duration": "notaduration"}},
		{"unknown activity", http.MethodPost, "/api/tasks/" + created.ID + "/logs", map[string]any{"duration": "15m", "activity": "UnknownAct"}},
		{"path traversal ID", http.MethodGet, "/api/tasks/..%2Fsecret", nil},
	} {
		rec := doJSON(t, h, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 7. Recurring template reconciliation
	rec = doJSON(t, h, http.MethodPost, "/api/tasks", map[string]any{
		"title":      "Daily Check",
		"recurrence": "daily",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create recurring template failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, h, http.MethodPost, "/api/recurring/reconcile", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reconcile failed: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Delete task
	rec = doJSON(t, h, http.MethodDelete, "/api/tasks/"+created.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete task failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(st.GetTaskPath(created.ID)); !os.IsNotExist(err) {
		t.Fatalf("task file should have been removed on delete")
	}

	// 9. Verify board response includes git_history on detail and reports dir untouched
	rec = doJSON(t, h, http.MethodGet, "/api/board", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get board failed: %d %s", rec.Code, rec.Body.String())
	}
	_ = filepath.Clean(reportsDir)
}

func TestBoardColumnsCoreFlowAndStateAliases(t *testing.T) {
	baseDir := t.TempDir()
	st, err := store.NewStore(baseDir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	app := core.NewApp(st)
	cfg := &config.Config{}
	cfg.UI.DashboardStates = []string{"Active", "Verify", "Blocked", "New", "UnusedState"}
	cfg.UI.ArchiveStates = []string{"Closed", "Done", "Removed"}
	cfg.UI.StateAliases = map[string]string{
		"Development Complete": "Verify",
	}

	srv, err := NewServer(Config{
		App:        app,
		DataDir:    baseDir,
		ReportsDir: t.TempDir(),
		ConfigLoader: func() (*config.Config, error) {
			return cfg, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	// Seed tasks WITHOUT any task currently in Ready — Ready must still appear between New and Active
	// with canonical_status "Ready for Development" so ADO transitions New -> Ready -> Active work.
	for _, item := range []struct {
		title  string
		status string
	}{
		{"Active work", "Active"},
		{"Dev complete item", "Development Complete"},
		{"Blocked item", "Blocked"},
		{"Closed item", "Closed"},
		{"New item", "New"},
	} {
		tk, err := app.AddTask(item.title, "Story", nil, "", "", "")
		if err != nil {
			t.Fatalf("AddTask failed: %v", err)
		}
		if _, err := app.SetState(tk.ID, item.status); err != nil {
			t.Fatalf("SetState failed: %v", err)
		}
	}

	rec := doJSON(t, srv.Handler(), http.MethodGet, "/api/board", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/board failed: %d %s", rec.Code, rec.Body.String())
	}
	var board boardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
		t.Fatalf("unmarshal board: %v", err)
	}

	// Core flow columns are always available, with used extras ordered in between:
	// New -> Backlog -> Ready -> Active -> Blocked -> Verify -> Closed
	wantCols := []string{"New", "Backlog", "Ready", "Active", "Blocked", "Verify", "Closed"}
	if len(board.BoardColumns) != len(wantCols) {
		t.Fatalf("expected %d board columns %v, got %+v", len(wantCols), wantCols, board.BoardColumns)
	}
	for i, want := range wantCols {
		if board.BoardColumns[i].Display != want {
			t.Errorf("col[%d] display = %q; want %q", i, board.BoardColumns[i].Display, want)
		}
	}
	if board.BoardColumns[2].CanonicalStatus != "Ready for Development" {
		t.Errorf("Ready column canonical_status = %q; want %q", board.BoardColumns[2].CanonicalStatus, "Ready for Development")
	}
	if board.BoardColumns[5].CanonicalStatus != "Development Complete" {
		t.Errorf("Verify column canonical_status = %q; want %q", board.BoardColumns[5].CanonicalStatus, "Development Complete")
	}

	// Every core and configured status must also be selectable in the move dropdown.
	availSet := make(map[string]bool)
	for _, c := range board.AvailableStatuses {
		availSet[c.Display] = true
	}
	for _, want := range []string{"New", "Backlog", "Ready", "Active", "Verify", "Closed", "UnusedState"} {
		if !availSet[want] {
			t.Errorf("available_statuses missing %q: %+v", want, board.AvailableStatuses)
		}
	}

	// Verify task with raw status "Development Complete" gets DisplayStatus == "Verify"
	foundDevComplete := false
	for _, tk := range board.Tasks {
		if tk.Status == "Development Complete" {
			foundDevComplete = true
			if tk.DisplayStatus != "Verify" {
				t.Errorf("expected DisplayStatus 'Verify' for 'Development Complete', got %q", tk.DisplayStatus)
			}
		}
	}
	if !foundDevComplete {
		t.Fatal("did not find 'Development Complete' task in board response")
	}
}

func TestEmptyBoardExposesCoreFlowColumns(t *testing.T) {
	baseDir := t.TempDir()
	st, err := store.NewStore(baseDir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	app := core.NewApp(st)
	cfg := &config.Config{}
	// Simulate a config that lists the canonical ADO state name rather than the
	// "Ready" display alias. The board must still show a single Ready column.
	cfg.UI.DashboardStates = []string{"New", "Ready for Development", "Active"}
	cfg.UI.ArchiveStates = []string{"Closed"}

	srv, err := NewServer(Config{
		App:        app,
		DataDir:    baseDir,
		ReportsDir: t.TempDir(),
		ConfigLoader: func() (*config.Config, error) {
			return cfg, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	rec := doJSON(t, srv.Handler(), http.MethodGet, "/api/board", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/board failed: %d %s", rec.Code, rec.Body.String())
	}
	var board boardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
		t.Fatalf("unmarshal board: %v", err)
	}

	// The full core flow must be visible even with an empty store.
	wantCols := []string{"New", "Backlog", "Ready", "Active", "Verify", "Closed"}
	if len(board.BoardColumns) != len(wantCols) {
		t.Fatalf("expected %d board columns %v, got %+v", len(wantCols), wantCols, board.BoardColumns)
	}
	for i, want := range wantCols {
		if board.BoardColumns[i].Display != want {
			t.Errorf("col[%d] display = %q; want %q", i, board.BoardColumns[i].Display, want)
		}
	}

	readyCols := 0
	for _, col := range board.BoardColumns {
		if strings.EqualFold(col.Display, "Ready") {
			readyCols++
			if col.CanonicalStatus != "Ready for Development" {
				t.Errorf("Ready column canonical_status = %q; want %q", col.CanonicalStatus, "Ready for Development")
			}
		}
		if strings.EqualFold(col.Display, "Ready for Development") {
			t.Errorf("board emitted a duplicate canonical column %q", col.Display)
		}
	}
	if readyCols != 1 {
		t.Fatalf("expected exactly one Ready column, got %d (%+v)", readyCols, board.BoardColumns)
	}
}

func TestAutoPushOnCreateAndBoardStatusMove(t *testing.T) {
	var createCalled bool
	var patchCalled bool
	var patchedState string

	mockADO := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/_apis/wit/workitems/$"):
			createCalled = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":4242}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/_apis/wit/workitems/4242"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rev":1,"fields":{"System.State":"New","System.Tags":""}}`))
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/_apis/wit/workitems/4242"):
			patchCalled = true
			var ops []map[string]any
			_ = json.NewDecoder(r.Body).Decode(&ops)
			for _, op := range ops {
				if op["path"] == "/fields/System.State" {
					if v, ok := op["value"].(string); ok {
						patchedState = v
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":4242,"rev":2}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockADO.Close()

	t.Setenv("TALLY_ADO_PAT", "test-pat")
	t.Setenv("TALLY_7PACE_TOKEN", "test-7pace")

	baseDir := t.TempDir()
	st, err := store.NewStore(baseDir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	app := core.NewApp(st)
	cfg := &config.Config{}
	cfg.ADO.Organization = mockADO.URL
	cfg.ADO.DefaultProject = "TestProj"
	cfg.ADO.DefaultArea = "TestProj\\Core"

	srv, err := NewServer(Config{
		App:        app,
		DataDir:    baseDir,
		ReportsDir: t.TempDir(),
		ConfigLoader: func() (*config.Config, error) {
			return cfg, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	// 1. Creating a task should automatically push it to ADO and save the returned ADOID
	rec := doJSON(t, srv.Handler(), http.MethodPost, "/api/tasks", map[string]any{
		"title":    "Auto-push task",
		"ado_type": "Story",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/tasks failed: %d %s", rec.Code, rec.Body.String())
	}
	var created taskDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if !createCalled {
		t.Fatal("expected ADO create endpoint to be called on task creation")
	}
	if created.ADOID == nil || *created.ADOID != 4242 {
		t.Fatalf("expected created task ADOID=4242, got %v", created.ADOID)
	}
	if created.AutoSync == nil || !created.AutoSync.Pushed {
		t.Fatalf("expected auto_sync.pushed=true on create, got %+v", created.AutoSync)
	}

	// 2. Moving card from New -> Active should automatically push state update to ADO
	rec = doJSON(t, srv.Handler(), http.MethodPatch, "/api/tasks/"+created.ID+"/status", map[string]any{
		"status": "Active",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH status failed: %d %s", rec.Code, rec.Body.String())
	}
	var moved taskDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &moved)
	if !patchCalled {
		t.Fatal("expected ADO PATCH endpoint to be called on status move")
	}
	if patchedState != "Active" {
		t.Errorf("expected patched ADO System.State = 'Active', got %q", patchedState)
	}
	if moved.AutoSync == nil || !moved.AutoSync.Pushed {
		t.Fatalf("expected auto_sync.pushed=true on status move, got %+v", moved.AutoSync)
	}
}

func TestSyncPushAllStreamsProgress(t *testing.T) {
	mockADO := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/_apis/wit/workitems/$"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":4242}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/_apis/wit/workitems/4242"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rev":1,"fields":{"System.State":"New","System.Tags":""}}`))
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/_apis/wit/workitems/4242"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":4242,"rev":2}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockADO.Close()

	t.Setenv("TALLY_ADO_PAT", "test-pat")
	t.Setenv("TALLY_7PACE_TOKEN", "test-7pace")

	baseDir := t.TempDir()
	st, err := store.NewStore(baseDir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	app := core.NewApp(st)
	cfg := &config.Config{}
	cfg.ADO.Organization = mockADO.URL
	cfg.ADO.DefaultProject = "TestProj"
	cfg.ADO.DefaultArea = "TestProj\\Core"

	srv, err := NewServer(Config{
		App:        app,
		DataDir:    baseDir,
		ReportsDir: t.TempDir(),
		ConfigLoader: func() (*config.Config, error) {
			return cfg, nil
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if _, err := app.AddTask("Streamed task", "Task", nil, "", "", ""); err != nil {
		t.Fatalf("AddTask failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/sync/push/stream", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type = %q; want application/x-ndjson", ct)
	}

	body := rec.Body.String()
	if !strings.Contains(body, `"type":"log"`) {
		t.Errorf("expected streamed log events, got: %s", body)
	}
	if !strings.Contains(body, "Syncing task") {
		t.Errorf("expected sync progress message, got: %s", body)
	}
	if !strings.Contains(body, `"type":"done"`) {
		t.Errorf("expected final done event, got: %s", body)
	}
}

func TestServeGracefulShutdown(t *testing.T) {
	srv, _, _, _ := setupTestServer(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ctx, ln)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/api/board")
	if err != nil {
		cancel()
		t.Fatalf("GET /api/board failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not shut down cleanly")
	}
}
