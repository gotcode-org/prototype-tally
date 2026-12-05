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
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gotcode.org/tally/internal/config"
	"gotcode.org/tally/internal/core"
	"gotcode.org/tally/internal/version"
)

//go:embed static/*
var staticFS embed.FS

const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 8080
	maxBodySize = 1 << 20 // 1 MiB
)

// Config configures the local Tally web server.
type Config struct {
	App          *core.App
	DataDir      string
	ReportsDir   string
	ConfigLoader func() (*config.Config, error)
	Host         string
	Port         int
	AllowRemote  bool
}

// ValidateBindHost enforces loopback-only binding unless allowRemote is true.
func ValidateBindHost(host string, allowRemote bool) error {
	h := strings.TrimSpace(host)
	if h == "" {
		return fmt.Errorf("bind host must not be empty")
	}
	if allowRemote {
		return nil
	}
	if strings.EqualFold(h, "localhost") {
		return nil
	}
	ip := net.ParseIP(h)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("refusing to bind to non-loopback host %q without --allow-remote (default is %s)", host, DefaultHost)
}

// Server serves the embedded Crucible web interface and REST API backed by core.App.
type Server struct {
	app        *core.App
	dataDir    string
	reportsDir string
	loadConfig func() (*config.Config, error)
	mu         sync.Mutex
	handler    http.Handler
}

// NewServer constructs a configured Tally web server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.App == nil || cfg.App.Store == nil {
		return nil, fmt.Errorf("core.App with initialized Store is required")
	}
	loader := cfg.ConfigLoader
	if loader == nil {
		loader = config.Load
	}
	reportsDir := cfg.ReportsDir
	if reportsDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			reportsDir = filepath.Join(home, ".local", "share", "tally", "reports")
		}
	}

	s := &Server{
		app:        cfg.App,
		dataDir:    cfg.DataDir,
		reportsDir: reportsDir,
		loadConfig: loader,
	}

	mux := http.NewServeMux()
	s.registerRoutes(mux)

	cop := http.NewCrossOriginProtection()
	s.handler = securityHeadersMiddleware(cop.Handler(mux))
	return s, nil
}

// Handler returns the root http.Handler (useful for httptest).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Serve serves HTTP requests on ln until ctx is cancelled, then gracefully shuts down.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

// syncWriteTimeout gives long-running ADO/7pace sync requests room to finish
// instead of being cut off by the server's default WriteTimeout.
const syncWriteTimeout = 30 * time.Minute

func extendWriteDeadline(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d))
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; object-src 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes(mux *http.ServeMux) {
	// Board & summary
	mux.HandleFunc("GET /api/board", s.handleGetBoard)
	mux.HandleFunc("GET /api/summary", s.handleGetSummary)
	mux.HandleFunc("GET /api/standup", s.handleGetStandup)
	mux.HandleFunc("POST /api/standup/save", s.handleSaveStandup)

	// Tasks CRUD & actions
	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("POST /api/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleGetTask)
	mux.HandleFunc("PUT /api/tasks/{id}", s.handleUpdateTask)
	mux.HandleFunc("PATCH /api/tasks/{id}/status", s.handleUpdateTaskStatus)
	mux.HandleFunc("PATCH /api/tasks/{id}/points", s.handleUpdateTaskPoints)
	mux.HandleFunc("POST /api/tasks/{id}/logs", s.handleLogTime)
	mux.HandleFunc("POST /api/tasks/{id}/start", s.handleStartTask)
	mux.HandleFunc("DELETE /api/tasks/{id}", s.handleDeleteTask)

	// Recurring
	mux.HandleFunc("POST /api/recurring/reconcile", s.handleReconcileRecurring)

	// ADO / 7pace Sync
	mux.HandleFunc("POST /api/sync/fetch", s.handleSyncFetch)
	mux.HandleFunc("POST /api/sync/fetch/stream", s.handleSyncFetchStream)
	mux.HandleFunc("POST /api/sync/push", s.handleSyncPushAll)
	mux.HandleFunc("POST /api/sync/push/stream", s.handleSyncPushAllStream)
	mux.HandleFunc("POST /api/sync/push/{id}", s.handleSyncPushSingle)
	mux.HandleFunc("POST /api/sync/push/{id}/stream", s.handleSyncPushSingleStream)
	mux.HandleFunc("POST /api/sync/resolve", s.handleResolveConflict)

	// Embedded static UI
	subFS, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(fmt.Sprintf("embedded static fs error: %v", err))
	}
	mux.Handle("GET /", http.FileServer(http.FS(subFS)))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func isValidTaskID(id string) bool {
	if id == "" || strings.Contains(id, "/") || strings.Contains(id, "\\") || strings.Contains(id, "..") {
		return false
	}
	return true
}

func (s *Server) safeLoadConfig() *config.Config {
	cfg, err := s.loadConfig()
	if err != nil || cfg == nil {
		return &config.Config{}
	}
	return cfg
}

// --- DTOs ---

type timeLogDTO struct {
	Timestamp  time.Time `json:"timestamp"`
	Seconds    int       `json:"seconds"`
	ActivityID string    `json:"activity_id,omitempty"`
	Synced     bool      `json:"synced"`
}

type autoSyncDTO struct {
	Pushed    bool      `json:"pushed"`
	Skipped   bool      `json:"skipped,omitempty"`
	Error     string    `json:"error,omitempty"`
	Logs      []string  `json:"logs,omitempty"`
	Conflicts []taskDTO `json:"conflicts,omitempty"`
}

type taskDTO struct {
	ID              string       `json:"id"`
	Title           string       `json:"title"`
	Status          string       `json:"status"`
	DisplayStatus   string       `json:"display_status"`
	IsArchived      bool         `json:"is_archived"`
	Tags            []string     `json:"tags"`
	SyncedTags      []string     `json:"synced_tags"`
	CreatedAt       time.Time    `json:"created_at"`
	UpdatedAt       time.Time    `json:"updated_at"`
	ADOID           *int         `json:"ado_id"`
	ADORev          int          `json:"ado_rev"`
	ADOType         string       `json:"ado_type"`
	StoryPoints     *float64     `json:"story_points"`
	Swimlane        string       `json:"swimlane"`
	Recurrence      string       `json:"recurrence"`
	TemplateID      string       `json:"template_id"`
	ParentID        string       `json:"parent_id"`
	TotalSeconds    int          `json:"total_seconds"`
	SyncedSeconds   int          `json:"synced_seconds"`
	UnsyncedSeconds int          `json:"unsynced_seconds"`
	ActiveTimer     *time.Time   `json:"active_timer"`
	TimeLogs        []timeLogDTO `json:"time_logs"`
	Body            string       `json:"body"`
	IsTemplate      bool         `json:"is_template"`
	IsBacklog       bool         `json:"is_backlog"`
	AutoSync        *autoSyncDTO `json:"auto_sync,omitempty"`
}

func resolveDisplayStatus(raw string, cfg *config.Config) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = string(core.StateNew)
	}
	if cfg != nil && len(cfg.UI.StateAliases) > 0 {
		if alias, ok := cfg.UI.StateAliases[s]; ok && strings.TrimSpace(alias) != "" {
			return strings.TrimSpace(alias)
		}
		for k, v := range cfg.UI.StateAliases {
			if strings.EqualFold(k, s) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	if strings.EqualFold(s, "Ready for Development") {
		return "Ready"
	}
	return s
}

func archiveStatesList(cfg *config.Config) []string {
	if cfg != nil && len(cfg.UI.ArchiveStates) > 0 {
		return cfg.UI.ArchiveStates
	}
	return []string{"Done", "Closed", "Removed"}
}

func isArchiveStatus(raw string, cfg *config.Config) bool {
	disp := resolveDisplayStatus(raw, cfg)
	for _, as := range archiveStatesList(cfg) {
		if strings.EqualFold(raw, as) || strings.EqualFold(disp, as) {
			return true
		}
	}
	return false
}

func toTaskDTO(t *core.Task, cfg *config.Config) taskDTO {
	tags := t.Tags
	if tags == nil {
		tags = []string{}
	}
	syncedTags := t.SyncedTags
	if syncedTags == nil {
		syncedTags = []string{}
	}
	logs := make([]timeLogDTO, 0, len(t.TimeLogs))
	for _, l := range t.TimeLogs {
		logs = append(logs, timeLogDTO{
			Timestamp:  l.Timestamp,
			Seconds:    l.Seconds,
			ActivityID: l.ActivityID,
			Synced:     l.Synced,
		})
	}
	status := string(t.Status)
	if status == "" {
		status = string(core.StateNew)
	}
	displayStatus := resolveDisplayStatus(status, cfg)
	return taskDTO{
		ID:              t.ID,
		Title:           t.Title,
		Status:          status,
		DisplayStatus:   displayStatus,
		IsArchived:      isArchiveStatus(status, cfg),
		Tags:            tags,
		SyncedTags:      syncedTags,
		CreatedAt:       t.CreatedAt,
		UpdatedAt:       t.UpdatedAt,
		ADOID:           t.ADOID,
		ADORev:          t.ADORev,
		ADOType:         t.ADOType,
		StoryPoints:     t.StoryPoints,
		Swimlane:        t.Swimlane,
		Recurrence:      t.Recurrence,
		TemplateID:      t.TemplateID,
		ParentID:        t.ParentID,
		TotalSeconds:    t.TotalSeconds,
		SyncedSeconds:   t.SyncedSeconds,
		UnsyncedSeconds: t.UnsyncedSeconds(),
		ActiveTimer:     t.ActiveTimer,
		TimeLogs:        logs,
		Body:            t.Body,
		IsTemplate:      strings.HasPrefix(t.ID, "recur-"),
		IsBacklog:       strings.HasPrefix(t.ID, "backlog-"),
	}
}

type boardColumnDTO struct {
	Display         string `json:"display"`
	CanonicalStatus string `json:"canonical_status"`
	IsArchive       bool   `json:"is_archive"`
}

func resolveCanonicalForDisplay(display string, cfg *config.Config, usedRaw map[string]string) string {
	lowerDisp := strings.ToLower(display)
	if cfg != nil && len(cfg.UI.StateAliases) > 0 {
		var keys []string
		for k, v := range cfg.UI.StateAliases {
			if strings.EqualFold(strings.TrimSpace(v), display) {
				keys = append(keys, k)
			}
		}
		if len(keys) > 0 {
			sort.Strings(keys)
			if raw, ok := usedRaw[lowerDisp]; ok {
				for _, k := range keys {
					if strings.EqualFold(k, raw) {
						return k
					}
				}
			}
			return keys[0]
		}
	}
	if raw, ok := usedRaw[lowerDisp]; ok && raw != "" {
		return raw
	}
	if strings.EqualFold(display, "Ready") {
		return "Ready for Development"
	}
	return display
}

// buildBoardColumns follows the same state aliasing & ordering rules as internal/ui/app.go.
// The core ADO flow (New -> Backlog -> Ready -> Active -> Verify -> Closed) is always
// rendered, with any other used/configured states slotted in around it.
func buildBoardColumns(tasks []*core.Task, cfg *config.Config) ([]boardColumnDTO, []boardColumnDTO) {
	dashOrder := []string{"New", "Active", "In Progress", "Backlog"}
	if cfg != nil && len(cfg.UI.DashboardStates) > 0 {
		dashOrder = cfg.UI.DashboardStates
	}
	archStates := archiveStatesList(cfg)

	usedActive := make(map[string]string) // lower(display) -> display
	usedRaw := make(map[string]string)    // lower(display) -> sample raw status

	for _, t := range tasks {
		if strings.HasPrefix(t.ID, "recur-") {
			continue
		}
		raw := strings.TrimSpace(string(t.Status))
		if raw == "" {
			raw = string(core.StateNew)
		}
		disp := resolveDisplayStatus(raw, cfg)
		key := strings.ToLower(disp)
		if _, exists := usedRaw[key]; !exists {
			usedRaw[key] = raw
		}
		if !isArchiveStatus(raw, cfg) {
			if _, exists := usedActive[key]; !exists {
				usedActive[key] = disp
			}
		}
	}

	var cols []boardColumnDTO
	seenCols := make(map[string]bool)
	addCol := func(display string, isArchive bool) {
		k := strings.ToLower(display)
		if seenCols[k] {
			return
		}
		seenCols[k] = true
		cols = append(cols, boardColumnDTO{
			Display:         display,
			CanonicalStatus: resolveCanonicalForDisplay(display, cfg, usedRaw),
			IsArchive:       isArchive,
		})
	}

	// Core flow columns are always rendered, even when empty, so the board
	// exposes the same stable transition path as the TUI/Shell.
	boardFlowOrder := []string{"New", "Backlog", "Ready", "Active", "In Progress", "Blocked", "Verify"}
	requiredFlow := map[string]bool{
		"new":     true,
		"backlog": true,
		"ready":   true,
		"active":  true,
		"verify":  true,
	}
	remainingActive := make(map[string]string, len(usedActive)+len(boardFlowOrder))
	for k, v := range usedActive {
		remainingActive[k] = v
	}
	for _, st := range boardFlowOrder {
		k := strings.ToLower(st)
		if requiredFlow[k] {
			if _, ok := remainingActive[k]; !ok {
				remainingActive[k] = resolveDisplayStatus(st, cfg)
			}
		}
	}
	// 1. Core and used states in left-to-right Kanban flow order.
	for _, st := range boardFlowOrder {
		k := strings.ToLower(st)
		if disp, ok := remainingActive[k]; ok {
			addCol(disp, false)
			delete(remainingActive, k)
		}
	}
	// 2. Any other used statuses from configured DashboardStates in configured order.
	for _, st := range dashOrder {
		k := strings.ToLower(resolveDisplayStatus(st, cfg))
		if disp, ok := remainingActive[k]; ok {
			addCol(disp, false)
			delete(remainingActive, k)
		}
	}
	// 3. Any remaining dynamically discovered used active statuses alphabetically.
	extraKeys := make([]string, 0, len(remainingActive))
	for k := range remainingActive {
		extraKeys = append(extraKeys, k)
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		addCol(remainingActive[k], false)
	}
	// 4. Always render a single archive column (prefer Closed) so the archive
	// destination is available even when no tasks are archived yet.
	primaryArch := "Closed"
	if len(archStates) > 0 {
		primaryArch = archStates[0]
		for _, a := range archStates {
			if strings.EqualFold(a, "Closed") {
				primaryArch = a
				break
			}
		}
	}
	addCol(resolveDisplayStatus(primaryArch, cfg), true)

	// Build available_statuses for dropdowns: all board columns plus every
	// configured dashboard/archive state, so a card can be moved into any
	// configured status even when that status has no column or tasks.
	avail := make([]boardColumnDTO, 0, len(cols)+len(dashOrder)+len(archStates))
	seenAvail := make(map[string]bool)
	addAvail := func(c boardColumnDTO) {
		k := strings.ToLower(c.Display)
		if seenAvail[k] {
			return
		}
		seenAvail[k] = true
		avail = append(avail, c)
	}
	for _, c := range cols {
		addAvail(c)
	}
	for _, st := range dashOrder {
		disp := resolveDisplayStatus(st, cfg)
		addAvail(boardColumnDTO{
			Display:         disp,
			CanonicalStatus: resolveCanonicalForDisplay(disp, cfg, usedRaw),
			IsArchive:       isArchiveStatus(st, cfg),
		})
	}
	for _, a := range archStates {
		disp := resolveDisplayStatus(a, cfg)
		addAvail(boardColumnDTO{
			Display:         disp,
			CanonicalStatus: resolveCanonicalForDisplay(disp, cfg, usedRaw),
			IsArchive:       true,
		})
	}

	return cols, avail
}

type uiConfigDTO struct {
	DashboardStates   []string          `json:"dashboard_states"`
	ArchiveStates     []string          `json:"archive_states"`
	StateAliases      map[string]string `json:"state_aliases"`
	Swimlanes         []string          `json:"swimlanes"`
	DefaultSwimlane   string            `json:"default_swimlane"`
	Activities        map[string]string `json:"activities"`
	DefaultActivityID string            `json:"default_activity_id"`
	ADOConfigured     bool              `json:"ado_configured"`
}

type dailyTaskBreakdownDTO struct {
	ID      string `json:"id"`
	ADOID   *int   `json:"ado_id"`
	ADOType string `json:"ado_type"`
	Title   string `json:"title"`
	Seconds int    `json:"seconds"`
}

type summaryDTO struct {
	DaySeconds     int                     `json:"day_seconds"`
	WeekSeconds    int                     `json:"week_seconds"`
	MonthSeconds   int                     `json:"month_seconds"`
	YearSeconds    int                     `json:"year_seconds"`
	TodayBreakdown []dailyTaskBreakdownDTO `json:"today_breakdown"`
}

type boardResponse struct {
	AppName           string           `json:"app_name"`
	AppVersion        string           `json:"app_version"`
	DataDir           string           `json:"data_dir"`
	Config            uiConfigDTO      `json:"config"`
	BoardColumns      []boardColumnDTO `json:"board_columns"`
	AvailableStatuses []boardColumnDTO `json:"available_statuses"`
	Tasks             []taskDTO        `json:"tasks"`
	Summary           summaryDTO       `json:"summary"`
}

func buildUIConfigDTO(cfg *config.Config) uiConfigDTO {
	dash := cfg.UI.DashboardStates
	if len(dash) == 0 {
		dash = []string{"New", "Active", "In Progress", "Backlog"}
	}
	arch := cfg.UI.ArchiveStates
	if len(arch) == 0 {
		arch = []string{"Done", "Closed", "Removed"}
	}
	aliases := cfg.UI.StateAliases
	if aliases == nil {
		aliases = map[string]string{}
	}
	swimlanes := cfg.ADO.Swimlanes
	if swimlanes == nil {
		swimlanes = []string{}
	}
	activities := cfg.SevenPace.Activities
	if activities == nil {
		activities = map[string]string{}
	}
	return uiConfigDTO{
		DashboardStates:   dash,
		ArchiveStates:     arch,
		StateAliases:      aliases,
		Swimlanes:         swimlanes,
		DefaultSwimlane:   cfg.ADO.DefaultSwimlane,
		Activities:        activities,
		DefaultActivityID: cfg.SevenPace.ActivityID,
		ADOConfigured:     cfg.ADO.Organization != "" && os.Getenv("TALLY_ADO_PAT") != "",
	}
}

func computeSummary(tasks []*core.Task, now time.Time) summaryDTO {
	var daySec, weekSec, monthSec, yearSec int
	todayMap := make(map[string]*dailyTaskBreakdownDTO)

	offset := int(time.Monday - now.Weekday())
	if offset > 0 {
		offset = -6
	}
	startOfWeek := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, offset)
	endOfWeek := startOfWeek.AddDate(0, 0, 7)

	for _, t := range tasks {
		for _, l := range t.TimeLogs {
			if l.Timestamp.Year() == now.Year() {
				yearSec += l.Seconds
				if l.Timestamp.Month() == now.Month() {
					monthSec += l.Seconds
					if l.Timestamp.Day() == now.Day() {
						daySec += l.Seconds
						if _, ok := todayMap[t.ID]; !ok {
							typ := t.ADOType
							if typ == "" {
								typ = "Task"
							}
							todayMap[t.ID] = &dailyTaskBreakdownDTO{
								ID:      t.ID,
								ADOID:   t.ADOID,
								ADOType: typ,
								Title:   t.Title,
							}
						}
						todayMap[t.ID].Seconds += l.Seconds
					}
				}
				if !l.Timestamp.Before(startOfWeek) && l.Timestamp.Before(endOfWeek) {
					weekSec += l.Seconds
				}
			}
		}
		if len(t.TimeLogs) == 0 && t.TotalSeconds > 0 {
			if t.CreatedAt.Year() == now.Year() {
				yearSec += t.TotalSeconds
				if t.CreatedAt.Month() == now.Month() {
					monthSec += t.TotalSeconds
					if t.CreatedAt.Day() == now.Day() {
						daySec += t.TotalSeconds
						if _, ok := todayMap[t.ID]; !ok {
							typ := t.ADOType
							if typ == "" {
								typ = "Task"
							}
							todayMap[t.ID] = &dailyTaskBreakdownDTO{
								ID:      t.ID,
								ADOID:   t.ADOID,
								ADOType: typ,
								Title:   t.Title,
							}
						}
						todayMap[t.ID].Seconds += t.TotalSeconds
					}
				}
				if !t.CreatedAt.Before(startOfWeek) && t.CreatedAt.Before(endOfWeek) {
					weekSec += t.TotalSeconds
				}
			}
		}
	}

	breakdown := make([]dailyTaskBreakdownDTO, 0, len(todayMap))
	for _, b := range todayMap {
		breakdown = append(breakdown, *b)
	}
	sort.Slice(breakdown, func(i, j int) bool {
		return breakdown[i].ID > breakdown[j].ID
	})

	return summaryDTO{
		DaySeconds:     daySec,
		WeekSeconds:    weekSec,
		MonthSeconds:   monthSec,
		YearSeconds:    yearSec,
		TodayBreakdown: breakdown,
	}
}

func buildStandupMarkdown(tasks []*core.Task, now time.Time) string {
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	yesterdayStart := todayStart.AddDate(0, 0, -1)

	var active, blocked, finished []*core.Task
	for _, t := range tasks {
		status := strings.ToLower(string(t.Status))
		if status == "active" || status == "in progress" || status == "doing" {
			active = append(active, t)
		} else if status == "blocked" || status == "paused" || status == "on hold" || status == "waiting" {
			blocked = append(blocked, t)
		} else if status == "closed" || status == "done" || status == "resolved" || status == "completed" {
			if !t.UpdatedAt.Before(yesterdayStart) {
				finished = append(finished, t)
			}
		}
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Standup - %s\n\n", now.Format("2006-01-02")))

	sb.WriteString("## Active\n")
	if len(active) == 0 {
		sb.WriteString("- *No active items*\n")
	} else {
		for _, t := range active {
			adoTag := ""
			if t.ADOID != nil {
				adoTag = fmt.Sprintf("[ADO-%d] ", *t.ADOID)
			}
			timeStr := ""
			if t.TotalSeconds > 0 {
				timeStr = fmt.Sprintf(" *(%.1fh tracked)*", float64(t.TotalSeconds)/3600.0)
			}
			sb.WriteString(fmt.Sprintf("- **%s%s**%s\n", adoTag, t.Title, timeStr))
		}
	}
	sb.WriteString("\n")

	sb.WriteString("## Blocked / Paused\n")
	if len(blocked) == 0 {
		sb.WriteString("- *No blocked items*\n")
	} else {
		for _, t := range blocked {
			adoTag := ""
			if t.ADOID != nil {
				adoTag = fmt.Sprintf("[ADO-%d] ", *t.ADOID)
			}
			sb.WriteString(fmt.Sprintf("- **%s%s**\n", adoTag, t.Title))
		}
	}
	sb.WriteString("\n")

	sb.WriteString("## Completed (Since Yesterday)\n")
	if len(finished) == 0 {
		sb.WriteString("- *No recently completed items*\n")
	} else {
		for _, t := range finished {
			adoTag := ""
			if t.ADOID != nil {
				adoTag = fmt.Sprintf("[ADO-%d] ", *t.ADOID)
			}
			timeStr := ""
			if t.TotalSeconds > 0 {
				timeStr = fmt.Sprintf(" *(%.1fh tracked)*", float64(t.TotalSeconds)/3600.0)
			}
			sb.WriteString(fmt.Sprintf("- **%s%s**%s\n", adoTag, t.Title, timeStr))
		}
	}
	sb.WriteString("\n")

	return sb.String()
}

// --- Handlers ---

func (s *Server) handleGetBoard(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.app.ListTasks("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID > tasks[j].ID
	})

	cfg := s.safeLoadConfig()
	dtos := make([]taskDTO, 0, len(tasks))
	for _, t := range tasks {
		dtos = append(dtos, toTaskDTO(t, cfg))
	}

	boardCols, availStatuses := buildBoardColumns(tasks, cfg)
	writeJSON(w, http.StatusOK, boardResponse{
		AppName:           "Tally",
		AppVersion:        version.Version,
		DataDir:           s.dataDir,
		Config:            buildUIConfigDTO(cfg),
		BoardColumns:      boardCols,
		AvailableStatuses: availStatuses,
		Tasks:             dtos,
		Summary:           computeSummary(tasks, time.Now()),
	})
}

func (s *Server) handleGetSummary(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.app.ListTasks("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, computeSummary(tasks, time.Now()))
}

func (s *Server) handleGetStandup(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.app.ListTasks("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now()
	md := buildStandupMarkdown(tasks, now)
	defaultPath := ""
	if s.reportsDir != "" {
		defaultPath = filepath.Join(s.reportsDir, fmt.Sprintf("standup_%s.md", now.Format("2006-01-02")))
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"markdown": md,
		"path":     defaultPath,
	})
}

func (s *Server) handleSaveStandup(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tasks, err := s.app.ListTasks("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.reportsDir == "" {
		writeError(w, http.StatusInternalServerError, "reports directory is not configured")
		return
	}
	if err := os.MkdirAll(s.reportsDir, 0755); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to create reports directory: %v", err))
		return
	}
	now := time.Now()
	md := buildStandupMarkdown(tasks, now)
	outPath := filepath.Join(s.reportsDir, fmt.Sprintf("standup_%s.md", now.Format("2006-01-02")))
	if err := os.WriteFile(outPath, []byte(md), 0644); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("failed to save standup report: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"markdown": md,
		"path":     outPath,
	})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	datePrefix := strings.TrimSpace(r.URL.Query().Get("date"))
	tasks, err := s.app.ListTasks(datePrefix)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID > tasks[j].ID
	})
	cfg := s.safeLoadConfig()
	dtos := make([]taskDTO, 0, len(tasks))
	for _, t := range tasks {
		dtos = append(dtos, toTaskDTO(t, cfg))
	}
	writeJSON(w, http.StatusOK, dtos)
}

type createTaskRequest struct {
	Title       string   `json:"title"`
	Status      string   `json:"status"`
	ADOType     string   `json:"ado_type"`
	StoryPoints *float64 `json:"story_points"`
	Swimlane    string   `json:"swimlane"`
	Recurrence  string   `json:"recurrence"`
	ParentID    string   `json:"parent_id"`
	Tags        []string `json:"tags"`
	Body        string   `json:"body"`
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req createTaskRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	if req.StoryPoints != nil && *req.StoryPoints < 0 {
		writeError(w, http.StatusBadRequest, "story_points must be non-negative")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tags := cleanStringSlice(req.Tags)
	task, err := s.app.AddTask(
		req.Title,
		strings.TrimSpace(req.ADOType),
		tags,
		strings.TrimSpace(req.Recurrence),
		strings.TrimSpace(req.ParentID),
		strings.TrimSpace(req.Swimlane),
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	needsSave := false
	if st := strings.TrimSpace(req.Status); st != "" && st != string(task.Status) {
		task.Status = core.TaskState(st)
		needsSave = true
	}
	if req.StoryPoints != nil {
		pts := *req.StoryPoints
		task.StoryPoints = &pts
		needsSave = true
	}
	if strings.TrimSpace(req.Body) != "" {
		task.Body = req.Body
		needsSave = true
	}
	if needsSave {
		task.UpdatedAt = time.Now()
		if err := s.app.Store.Save(task); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.app.Store.CommitChanges(fmt.Sprintf("tally web: Updated initial fields for %s", task.ID))
	}

	cfg := s.safeLoadConfig()
	autoSync := s.tryAutoPush(cfg, task.ID)
	if reloaded, err := s.app.Store.Load(task.ID); err == nil {
		task = reloaded
	}
	dto := toTaskDTO(task, cfg)
	dto.AutoSync = autoSync
	writeJSON(w, http.StatusCreated, dto)
}

type gitCommitDTO struct {
	Hash    string `json:"hash"`
	Date    string `json:"date"`
	Message string `json:"message"`
}

type taskDetailResponse struct {
	Task       taskDTO        `json:"task"`
	Path       string         `json:"path"`
	GitHistory []gitCommitDTO `json:"git_history"`
}

func (s *Server) readTaskGitHistory(taskPath string) []gitCommitDTO {
	if s.dataDir == "" || taskPath == "" {
		return []gitCommitDTO{}
	}
	cmd := exec.Command("git", "log", "--format=%h|%aI|%s", "-n", "15", "--", taskPath)
	cmd.Dir = s.dataDir
	out, err := cmd.Output()
	if err != nil {
		return []gitCommitDTO{}
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	res := make([]gitCommitDTO, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) == 3 {
			res = append(res, gitCommitDTO{
				Hash:    parts[0],
				Date:    parts[1],
				Message: parts[2],
			})
		}
	}
	return res
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	task, err := s.app.Store.Load(id)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}
	path := s.app.Store.GetTaskPath(task.ID)
	writeJSON(w, http.StatusOK, taskDetailResponse{
		Task:       toTaskDTO(task, s.safeLoadConfig()),
		Path:       path,
		GitHistory: s.readTaskGitHistory(path),
	})
}

type updateTaskRequest struct {
	Title            *string   `json:"title"`
	Status           *string   `json:"status"`
	ADOType          *string   `json:"ado_type"`
	StoryPoints      *float64  `json:"story_points"`
	ClearStoryPoints bool      `json:"clear_story_points"`
	Swimlane         *string   `json:"swimlane"`
	Recurrence       *string   `json:"recurrence"`
	ParentID         *string   `json:"parent_id"`
	Tags             *[]string `json:"tags"`
	Body             *string   `json:"body"`
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	var req updateTaskRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		writeError(w, http.StatusBadRequest, "title cannot be empty")
		return
	}
	if req.Status != nil && strings.TrimSpace(*req.Status) == "" {
		writeError(w, http.StatusBadRequest, "status cannot be empty")
		return
	}
	if req.StoryPoints != nil && *req.StoryPoints < 0 {
		writeError(w, http.StatusBadRequest, "story_points must be non-negative")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.app.Store.Load(id)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}

	// Only mutate explicitly supplied fields; preserve ADOID, ADORev, SyncedTags,
	// TotalSeconds, SyncedSeconds, ActiveTimer, TimeLogs, TemplateID, CreatedAt.
	if req.Title != nil {
		task.Title = strings.TrimSpace(*req.Title)
	}
	if req.Status != nil {
		task.Status = core.TaskState(strings.TrimSpace(*req.Status))
	}
	if req.ADOType != nil {
		task.ADOType = strings.TrimSpace(*req.ADOType)
	}
	if req.ClearStoryPoints {
		task.StoryPoints = nil
	} else if req.StoryPoints != nil {
		pts := *req.StoryPoints
		task.StoryPoints = &pts
	}
	if req.Swimlane != nil {
		task.Swimlane = strings.TrimSpace(*req.Swimlane)
	}
	if req.Recurrence != nil {
		task.Recurrence = strings.TrimSpace(*req.Recurrence)
	}
	if req.ParentID != nil {
		pid := strings.TrimSpace(*req.ParentID)
		if pid == task.ID {
			writeError(w, http.StatusBadRequest, "task cannot be its own parent")
			return
		}
		task.ParentID = pid
	}
	if req.Tags != nil {
		task.Tags = cleanStringSlice(*req.Tags)
	}
	if req.Body != nil {
		task.Body = *req.Body
	}
	task.UpdatedAt = time.Now()

	if err := s.app.Store.Save(task); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.app.Store.CommitChanges(fmt.Sprintf("tally edit: Modified task %s", task.ID))

	writeJSON(w, http.StatusOK, toTaskDTO(task, s.safeLoadConfig()))
}

type statusUpdateRequest struct {
	Status string `json:"status"`
}

func (s *Server) handleUpdateTaskStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	var req statusUpdateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	st := strings.TrimSpace(req.Status)
	if st == "" {
		writeError(w, http.StatusBadRequest, "status is required")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.app.SetState(id, st)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}
	cfg := s.safeLoadConfig()
	autoSync := s.tryAutoPush(cfg, task.ID)
	if reloaded, err := s.app.Store.Load(task.ID); err == nil {
		task = reloaded
	}
	dto := toTaskDTO(task, cfg)
	dto.AutoSync = autoSync
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) tryAutoPush(cfg *config.Config, taskID string) *autoSyncDTO {
	// Never auto-push recurring templates.
	if strings.HasPrefix(taskID, "recur-") {
		return &autoSyncDTO{Skipped: true}
	}
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		// ADO is not configured / offline mode: skip silently.
		return &autoSyncDTO{Skipped: true}
	}

	var conflicts []*core.Task
	var syncErr error
	logs := collectLogs(func(ch chan<- string) {
		conflicts, syncErr = s.app.SyncSingle(cfg, adoPat, spToken, taskID, ch)
	})
	if syncErr != nil {
		return &autoSyncDTO{
			Pushed: false,
			Error:  syncErr.Error(),
			Logs:   logs,
		}
	}
	_ = s.app.Store.CommitChanges(fmt.Sprintf("tally push: Auto-pushed task %s to ADO", taskID))

	cDTOs := make([]taskDTO, 0, len(conflicts))
	for _, c := range conflicts {
		cDTOs = append(cDTOs, toTaskDTO(c, cfg))
	}
	return &autoSyncDTO{
		Pushed:    len(cDTOs) == 0,
		Logs:      logs,
		Conflicts: cDTOs,
	}
}

type pointsUpdateRequest struct {
	Points float64 `json:"points"`
}

func (s *Server) handleUpdateTaskPoints(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	var req pointsUpdateRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	if req.Points < 0 {
		writeError(w, http.StatusBadRequest, "points must be non-negative")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.app.SetPoints(id, req.Points)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toTaskDTO(task, s.safeLoadConfig()))
}

type logTimeRequest struct {
	Duration   string `json:"duration"`
	Activity   string `json:"activity"`
	ActivityID string `json:"activity_id"`
	Date       string `json:"date"` // optional YYYY-MM-DD
}

func (s *Server) handleLogTime(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	var req logTimeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	durStr := strings.TrimSpace(req.Duration)
	if durStr == "" {
		writeError(w, http.StatusBadRequest, "duration is required (e.g. 30m, 1h30m)")
		return
	}
	parsedDur, err := time.ParseDuration(durStr)
	if err != nil || parsedDur <= 0 {
		writeError(w, http.StatusBadRequest, "duration must be a valid positive duration (e.g. 30m, 1.5h)")
		return
	}

	var logDate time.Time
	if ds := strings.TrimSpace(req.Date); ds != "" {
		parsed, err := time.ParseInLocation("2006-01-02", ds, time.Local)
		if err != nil {
			writeError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
			return
		}
		logDate = parsed
	}

	cfg := s.safeLoadConfig()
	activityID := strings.TrimSpace(req.ActivityID)
	if activityID == "" {
		actName := strings.TrimSpace(req.Activity)
		if actName != "" && actName != "Default" {
			if guid, ok := cfg.SevenPace.Activities[actName]; ok {
				activityID = guid
			} else {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("activity %q not found in config", actName))
				return
			}
		} else {
			activityID = cfg.SevenPace.ActivityID
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.app.LogTime(id, durStr, activityID, logDate)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toTaskDTO(task, cfg))
}

func (s *Server) handleStartTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.app.StartTask(id); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			code = http.StatusNotFound
		}
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started"})
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.app.DeleteTask(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReconcileRecurring(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.app.ReconcileRecurringTasks(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.app.Store.CommitChanges("tally web: Reconciled recurring tasks")
	writeJSON(w, http.StatusOK, map[string]string{"status": "reconciled"})
}

// --- ADO / 7pace Sync ---

func syncCredentials(cfg *config.Config) (string, string, error) {
	adoPat := os.Getenv("TALLY_ADO_PAT")
	if adoPat == "" {
		return "", "", fmt.Errorf("TALLY_ADO_PAT environment variable is not set")
	}
	if cfg.ADO.Organization == "" {
		return "", "", fmt.Errorf("ADO Organization is missing in ~/.config/tally/config.yaml")
	}
	spToken := os.Getenv("TALLY_7PACE_TOKEN")
	if spToken == "" {
		spToken = adoPat
	}
	return adoPat, spToken, nil
}

type syncResponse struct {
	Logs      []string  `json:"logs"`
	Conflicts []taskDTO `json:"conflicts"`
}

func collectLogs(fn func(logCh chan<- string)) []string {
	ch := make(chan string, 256)
	var logs []string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for msg := range ch {
			trimmed := strings.TrimSpace(msg)
			if trimmed != "" {
				logs = append(logs, trimmed)
			}
		}
	}()
	fn(ch)
	close(ch)
	wg.Wait()
	if logs == nil {
		logs = []string{}
	}
	return logs
}

type syncStreamEvent struct {
	Type      string    `json:"type"`
	Message   string    `json:"message,omitempty"`
	Error     string    `json:"error,omitempty"`
	Conflicts []taskDTO `json:"conflicts,omitempty"`
}

func tasksToDTOs(tasks []*core.Task, cfg *config.Config) []taskDTO {
	out := make([]taskDTO, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, toTaskDTO(t, cfg))
	}
	return out
}

// streamSyncEvents runs a sync operation and streams its log messages to the
// client as newline-delimited JSON, followed by a final done/error event.
func streamSyncEvents(w http.ResponseWriter, r *http.Request, run func(logCh chan<- string) ([]taskDTO, error)) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch := make(chan string, 256)
	type syncResult struct {
		conflicts []taskDTO
		err       error
	}
	doneCh := make(chan syncResult, 1)
	go func() {
		conflicts, err := run(ch)
		close(ch)
		doneCh <- syncResult{conflicts: conflicts, err: err}
	}()

	enc := json.NewEncoder(w)
	writeEvent := func(ev syncStreamEvent) bool {
		extendWriteDeadline(w, syncWriteTimeout)
		if err := enc.Encode(ev); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	ctxDone := r.Context().Done()
	clientGone := false
	for {
		select {
		case <-ctxDone:
			// Keep draining the log channel so the sync goroutine can finish
			// and release its lock even after the client disconnects.
			ctxDone = nil
			clientGone = true
		case msg, ok := <-ch:
			if !ok {
				res := <-doneCh
				if clientGone {
					return
				}
				if res.err != nil {
					writeEvent(syncStreamEvent{Type: "error", Error: res.err.Error()})
					return
				}
				writeEvent(syncStreamEvent{Type: "done", Conflicts: res.conflicts})
				return
			}
			if clientGone {
				continue
			}
			msg = strings.TrimSpace(msg)
			if msg == "" {
				continue
			}
			if !writeEvent(syncStreamEvent{Type: "log", Message: msg}) {
				clientGone = true
			}
		}
	}
}

func (s *Server) handleSyncFetch(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var conflicts []*core.Task
	var syncErr error
	logs := collectLogs(func(ch chan<- string) {
		conflicts, syncErr = s.app.Fetch(cfg, adoPat, spToken, nil, ch)
	})
	if syncErr != nil {
		writeError(w, http.StatusBadGateway, syncErr.Error())
		return
	}
	_ = s.app.ReconcileRecurringTasks()
	_ = s.app.Store.CommitChanges("tally fetch: Synced all active tasks with ADO")

	cDTOs := make([]taskDTO, 0, len(conflicts))
	for _, c := range conflicts {
		cDTOs = append(cDTOs, toTaskDTO(c, cfg))
	}
	writeJSON(w, http.StatusOK, syncResponse{Logs: logs, Conflicts: cDTOs})
}

func (s *Server) handleSyncPushAll(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var syncErr error
	logs := collectLogs(func(ch chan<- string) {
		syncErr = s.app.Sync(cfg, adoPat, spToken, ch)
	})
	if syncErr != nil {
		writeError(w, http.StatusBadGateway, syncErr.Error())
		return
	}
	_ = s.app.Store.CommitChanges("tally push: Pushed offline changes to ADO and 7pace")
	writeJSON(w, http.StatusOK, syncResponse{Logs: logs, Conflicts: []taskDTO{}})
}

func (s *Server) handleSyncPushSingle(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var conflicts []*core.Task
	var syncErr error
	logs := collectLogs(func(ch chan<- string) {
		conflicts, syncErr = s.app.SyncSingle(cfg, adoPat, spToken, id, ch)
	})
	if syncErr != nil {
		writeError(w, http.StatusBadGateway, syncErr.Error())
		return
	}
	_ = s.app.Store.CommitChanges(fmt.Sprintf("tally push: Pushed task %s to ADO", id))

	cDTOs := make([]taskDTO, 0, len(conflicts))
	for _, c := range conflicts {
		cDTOs = append(cDTOs, toTaskDTO(c, cfg))
	}
	writeJSON(w, http.StatusOK, syncResponse{Logs: logs, Conflicts: cDTOs})
}

func (s *Server) handleSyncFetchStream(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	streamSyncEvents(w, r, func(ch chan<- string) ([]taskDTO, error) {
		conflicts, err := s.app.Fetch(cfg, adoPat, spToken, nil, ch)
		if err != nil {
			return nil, err
		}
		_ = s.app.ReconcileRecurringTasks()
		_ = s.app.Store.CommitChanges("tally fetch: Synced all active tasks with ADO")
		return tasksToDTOs(conflicts, cfg), nil
	})
}

func (s *Server) handleSyncPushAllStream(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	streamSyncEvents(w, r, func(ch chan<- string) ([]taskDTO, error) {
		if err := s.app.Sync(cfg, adoPat, spToken, ch); err != nil {
			return nil, err
		}
		_ = s.app.Store.CommitChanges("tally push: Pushed offline changes to ADO and 7pace")
		return nil, nil
	})
}

func (s *Server) handleSyncPushSingleStream(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, syncWriteTimeout)
	id := r.PathValue("id")
	if !isValidTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task ID")
		return
	}
	cfg := s.safeLoadConfig()
	adoPat, spToken, err := syncCredentials(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	streamSyncEvents(w, r, func(ch chan<- string) ([]taskDTO, error) {
		conflicts, err := s.app.SyncSingle(cfg, adoPat, spToken, id, ch)
		if err != nil {
			return nil, err
		}
		_ = s.app.Store.CommitChanges(fmt.Sprintf("tally push: Pushed task %s to ADO", id))
		return tasksToDTOs(conflicts, cfg), nil
	})
}

type resolveConflictRequest struct {
	Action string  `json:"action"` // "overwrite" | "keep_local"
	Remote taskDTO `json:"remote"`
}

func (s *Server) handleResolveConflict(w http.ResponseWriter, r *http.Request) {
	var req resolveConflictRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	if !isValidTaskID(req.Remote.ID) {
		writeError(w, http.StatusBadRequest, "invalid remote task ID")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch req.Action {
	case "overwrite":
		local, err := s.app.Store.Load(req.Remote.ID)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		local.Title = req.Remote.Title
		local.Status = core.TaskState(req.Remote.Status)
		local.ADORev = req.Remote.ADORev
		local.ADOType = req.Remote.ADOType
		local.StoryPoints = req.Remote.StoryPoints
		local.Swimlane = req.Remote.Swimlane
		local.Tags = req.Remote.Tags
		local.Body = req.Remote.Body
		local.UpdatedAt = time.Now()
		if err := s.app.Store.Save(local); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.app.Store.CommitChanges(fmt.Sprintf("tally conflict: Overwrote local %s with remote ADO rev %d", local.ID, local.ADORev))
		writeJSON(w, http.StatusOK, toTaskDTO(local, s.safeLoadConfig()))
	case "keep_local":
		local, err := s.app.Store.Load(req.Remote.ID)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		local.ADORev = req.Remote.ADORev
		local.UpdatedAt = time.Now()
		if err := s.app.Store.Save(local); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.app.Store.CommitChanges(fmt.Sprintf("tally conflict: Kept local %s at ADO rev %d", local.ID, local.ADORev))
		writeJSON(w, http.StatusOK, toTaskDTO(local, s.safeLoadConfig()))
	default:
		writeError(w, http.StatusBadRequest, "action must be 'overwrite' or 'keep_local'")
	}
}

func cleanStringSlice(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
