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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestServerRenderedCreateTask(t *testing.T) {
	srv, app, _, _ := setupTestServer(t)
	handler := srv.Handler()

	page := doJSON(t, handler, http.MethodGet, "/tasks/new", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /tasks/new status = %d; want 200", page.Code)
	}
	if ct := page.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET /tasks/new Content-Type = %q; want text/html", ct)
	}
	body := page.Body.String()
	for _, marker := range []string{"Create Task", `action="/tasks"`, `name="title"`} {
		if !strings.Contains(body, marker) {
			t.Errorf("GET /tasks/new missing marker %q", marker)
		}
	}

	form := url.Values{
		"title":    {"Server rendered task"},
		"status":   {"New"},
		"ado_type": {"Task"},
		"swimlane": {"Platform"},
		"tags":     {"backend, urgent"},
		"body":     {"# Description"},
	}
	req := httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /tasks status = %d; want 303 (body: %s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/?created=") {
		t.Fatalf("POST /tasks Location = %q; want /?created=<id>", loc)
	}

	tasks, err := app.ListTasks("")
	if err != nil {
		t.Fatalf("ListTasks failed: %v", err)
	}
	found := false
	for _, task := range tasks {
		if task.Title != "Server rendered task" {
			continue
		}
		found = true
		if task.Swimlane != "Platform" {
			t.Errorf("created task swimlane = %q; want Platform", task.Swimlane)
		}
		if len(task.Tags) != 2 {
			t.Errorf("created task tags = %v; want 2 tags", task.Tags)
		}
	}
	if !found {
		t.Fatal("created task was not persisted")
	}
}
