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
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gotcode.org/tally/internal/core"
)

//go:embed templates/new_task.html
var newTaskFS embed.FS

var newTaskTmpl = template.Must(template.ParseFS(newTaskFS, "templates/new_task.html"))

var (
	formADOTypes    = []string{"Task", "Story", "Technical Story", "Bug"}
	formRecurrences = []string{"", "daily", "weekdays", "weekly", "monthly"}
)

type newTaskPageData struct {
	Statuses        []boardColumnDTO
	Swimlanes       []string
	DefaultSwimlane string
	Parents         []*core.Task
	ADOTypes        []string
	Recurrences     []string

	Title       string
	Status      string
	ADOType     string
	StoryPoints string
	Swimlane    string
	Recurrence  string
	ParentID    string
	Tags        string
	Body        string
	Error       string
}

func (s *Server) registerServerFormRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /tasks/new", s.handleNewTaskPage)
	mux.HandleFunc("POST /tasks", s.handleCreateTaskForm)
}

func (s *Server) handleNewTaskPage(w http.ResponseWriter, r *http.Request) {
	data, err := s.newTaskPageData()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderNewTaskPage(w, http.StatusOK, data)
}

func (s *Server) handleCreateTaskForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	req := createTaskRequest{
		Title:      strings.TrimSpace(r.PostForm.Get("title")),
		Status:     strings.TrimSpace(r.PostForm.Get("status")),
		ADOType:    strings.TrimSpace(r.PostForm.Get("ado_type")),
		Swimlane:   strings.TrimSpace(r.PostForm.Get("swimlane")),
		Recurrence: strings.TrimSpace(r.PostForm.Get("recurrence")),
		ParentID:   strings.TrimSpace(r.PostForm.Get("parent_id")),
		Tags:       splitCommaList(r.PostForm.Get("tags")),
		Body:       r.PostForm.Get("body"),
	}

	if rawPoints := strings.TrimSpace(r.PostForm.Get("story_points")); rawPoints != "" {
		points, err := strconv.ParseFloat(rawPoints, 64)
		if err != nil || points < 0 {
			s.renderNewTaskFormError(w, r, http.StatusBadRequest, "Story points must be a non-negative number.")
			return
		}
		req.StoryPoints = &points
	}

	dto, status, err := s.createTaskFromRequest(req)
	if err != nil {
		s.renderNewTaskFormError(w, r, status, err.Error())
		return
	}
	http.Redirect(w, r, "/?created="+url.QueryEscape(dto.ID), http.StatusSeeOther)
}

func (s *Server) renderNewTaskFormError(w http.ResponseWriter, r *http.Request, status int, message string) {
	data, err := s.newTaskPageDataFromForm(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.Error = message
	s.renderNewTaskPage(w, status, data)
}

func (s *Server) renderNewTaskPage(w http.ResponseWriter, status int, data newTaskPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := newTaskTmpl.Execute(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) newTaskPageData() (newTaskPageData, error) {
	tasks, err := s.app.ListTasks("")
	if err != nil {
		return newTaskPageData{}, err
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID > tasks[j].ID
	})

	cfg := s.safeLoadConfig()
	_, available := buildBoardColumns(tasks, cfg)
	uiCfg := buildUIConfigDTO(cfg)

	status := ""
	for _, st := range available {
		if strings.EqualFold(st.Display, "New") {
			status = st.CanonicalStatus
			break
		}
	}
	if status == "" && len(available) > 0 {
		status = available[0].CanonicalStatus
	}

	parents := make([]*core.Task, 0, len(tasks))
	for _, task := range tasks {
		if strings.HasPrefix(task.ID, "recur-") {
			continue
		}
		parents = append(parents, task)
	}

	return newTaskPageData{
		Statuses:        available,
		Swimlanes:       uiCfg.Swimlanes,
		DefaultSwimlane: uiCfg.DefaultSwimlane,
		Parents:         parents,
		ADOTypes:        formADOTypes,
		Recurrences:     formRecurrences,
		Status:          status,
		ADOType:         formADOTypes[0],
		Swimlane:        uiCfg.DefaultSwimlane,
	}, nil
}

func (s *Server) newTaskPageDataFromForm(r *http.Request) (newTaskPageData, error) {
	data, err := s.newTaskPageData()
	if err != nil {
		return newTaskPageData{}, err
	}
	data.Title = r.PostForm.Get("title")
	data.Status = r.PostForm.Get("status")
	data.ADOType = r.PostForm.Get("ado_type")
	data.StoryPoints = r.PostForm.Get("story_points")
	data.Swimlane = r.PostForm.Get("swimlane")
	data.Recurrence = r.PostForm.Get("recurrence")
	data.ParentID = r.PostForm.Get("parent_id")
	data.Tags = r.PostForm.Get("tags")
	data.Body = r.PostForm.Get("body")
	return data, nil
}

func splitCommaList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (s *Server) createTaskFromRequest(req createTaskRequest) (taskDTO, int, error) {
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		return taskDTO{}, http.StatusBadRequest, fmt.Errorf("title is required")
	}
	if req.StoryPoints != nil && *req.StoryPoints < 0 {
		return taskDTO{}, http.StatusBadRequest, fmt.Errorf("story_points must be non-negative")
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
		return taskDTO{}, http.StatusInternalServerError, err
	}

	needsSave := false
	if st := strings.TrimSpace(req.Status); st != "" && st != string(task.Status) {
		task.Status = core.TaskState(st)
		needsSave = true
	}
	if req.StoryPoints != nil {
		points := *req.StoryPoints
		task.StoryPoints = &points
		needsSave = true
	}
	if strings.TrimSpace(req.Body) != "" {
		task.Body = req.Body
		needsSave = true
	}
	if needsSave {
		task.UpdatedAt = time.Now()
		if err := s.app.Store.Save(task); err != nil {
			return taskDTO{}, http.StatusInternalServerError, err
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
	return dto, http.StatusCreated, nil
}
