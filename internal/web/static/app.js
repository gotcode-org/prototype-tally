"use strict";

(() => {
  const ADO_TYPES = ["Task", "Story", "Technical Story", "Bug"];
  const RECURRENCES = ["", "daily", "weekdays", "weekly", "monthly"];

  function initialViewFromHash() {
    if (window.location.hash === "#grid") return "grid";
    if (window.location.hash === "#reports") return "reports";
    return "board";
  }

  const state = {
    board: null,
    standup: null,
    view: initialViewFromHash(), // "board" | "grid" | "reports"
    filters: {
      search: "",
      scope: "active", // "active" | "archive" | "templates" | "all"
      adoType: "all",
      status: "all",
      swimlane: "all",
    },
    sort: {
      key: "id",
      dir: "desc",
    },
    selectedID: null,
    editorOpen: false,
    editorTab: "edit", // "edit" | "body" | "logs" | "history"
    detail: null,
    editorError: "",
    editorDirty: false,
    editorBaseline: null,
    saving: false,
    dragTaskID: null,
  };

  let toastTimer = null;

  function showToast(msg, isError = false) {
    const el = document.getElementById("toast");
    el.textContent = msg;
    el.className = "toast" + (isError ? " error" : "");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.add("hidden"), 3500);
  }

  async function api(path, options = {}) {
    const opts = {
      headers: { "Content-Type": "application/json" },
      ...options,
    };
    const res = await fetch(path, opts);
    if (res.status === 204) return null;
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(data.error || `Request failed (${res.status})`);
    }
    return data;
  }

  async function apiStream(path, onLog) {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json", "Accept": "application/x-ndjson" },
    });
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      throw new Error(data.error || `Request failed (${res.status})`);
    }
    if (!res.body) throw new Error("Streaming is not supported by this browser");

    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";
    let doneEvent = null;

    const handleLine = (line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let evt;
      try {
        evt = JSON.parse(trimmed);
      } catch {
        return;
      }
      if (evt.type === "log") {
        onLog(evt.message || "");
      } else if (evt.type === "done") {
        doneEvent = evt;
      } else if (evt.type === "error") {
        throw new Error(evt.error || "Sync failed");
      }
    };

    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      let idx;
      while ((idx = buffer.indexOf("\n")) >= 0) {
        const line = buffer.slice(0, idx);
        buffer = buffer.slice(idx + 1);
        handleLine(line);
      }
    }
    buffer += decoder.decode();
    if (buffer.trim()) handleLine(buffer);
    if (!doneEvent) throw new Error("Sync stream ended unexpectedly");
    return doneEvent;
  }

  function escapeHTML(str) {
    return String(str ?? "")
      .replaceAll("&", "&amp;")
      .replaceAll("<", "&lt;")
      .replaceAll(">", "&gt;")
      .replaceAll('"', "&quot;")
      .replaceAll("'", "&#39;");
  }

  function formatHours(sec) {
    if (!sec) return "0.0h";
    return `${(sec / 3600).toFixed(1)}h`;
  }

  function formatDuration(sec) {
    if (!sec) return "0m";
    const h = Math.floor(sec / 3600);
    const m = Math.round((sec % 3600) / 60);
    if (h > 0 && m > 0) return `${h}h ${m}m`;
    if (h > 0) return `${h}h`;
    return `${m}m`;
  }

  function formatDateShort(ts) {
    if (!ts) return "—";
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return ts;
    return d.toLocaleDateString(undefined, { month: "short", day: "numeric" }) +
      " " + d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
  }

  function formatDateFull(ts) {
    if (!ts) return "—";
    const d = new Date(ts);
    if (Number.isNaN(d.getTime())) return ts;
    return d.toLocaleString();
  }

  function resolveDisplayStatus(raw) {
    const s = String(raw || "New").trim() || "New";
    const aliases = state.board?.config?.state_aliases || {};
    if (aliases[s]) return aliases[s];
    for (const [k, v] of Object.entries(aliases)) {
      if (k.toLowerCase() === s.toLowerCase() && v) return v;
    }
    if (s.toLowerCase() === "ready for development") return "Ready";
    return s;
  }

  function isArchiveStatus(statusOrTask) {
    if (statusOrTask && typeof statusOrTask === "object") {
      if (typeof statusOrTask.is_archived === "boolean") return statusOrTask.is_archived;
      statusOrTask = statusOrTask.status;
    }
    const raw = String(statusOrTask || "").toLowerCase();
    const disp = resolveDisplayStatus(statusOrTask).toLowerCase();
    const list = (state.board?.config?.archive_states || ["Done", "Closed", "Removed"]).map((x) => x.toLowerCase());
    return list.includes(raw) || list.includes(disp);
  }

  function isBlockedStatus(status) {
    const s = resolveDisplayStatus(status).toLowerCase();
    return ["blocked", "paused", "on hold", "waiting"].includes(s);
  }

  function statusBadgeClass(status) {
    const disp = resolveDisplayStatus(status).toLowerCase();
    if (isArchiveStatus(status)) return "status-badge status-archive";
    if (isBlockedStatus(status)) return "status-badge status-blocked";
    if (disp === "backlog" || disp === "new") return "status-badge status-muted";
    return "status-badge";
  }

  function typeChipClass(adoType) {
    const t = String(adoType || "").toLowerCase();
    if (t.includes("story")) return "meta-chip chip-story";
    if (t.includes("bug")) return "meta-chip chip-bug";
    return "meta-chip chip-task";
  }

  function getBoardColumns() {
    return state.board?.board_columns || [];
  }

  function getAvailableStatuses() {
    return state.board?.available_statuses || getBoardColumns();
  }

  function statusOptionLabel(opt) {
    if (opt.canonical_status && opt.canonical_status.toLowerCase() !== opt.display.toLowerCase()) {
      return `${opt.display} (${opt.canonical_status})`;
    }
    return opt.display;
  }

  function getAllSwimlanes() {
    const set = new Set(state.board?.config?.swimlanes || []);
    for (const t of state.board?.tasks || []) {
      if (t.swimlane) set.add(t.swimlane);
    }
    return Array.from(set).sort((a, b) => a.localeCompare(b));
  }

  function getActivityName(actID) {
    if (!actID) return "Default";
    const acts = state.board?.config?.activities || {};
    for (const [name, guid] of Object.entries(acts)) {
      if (guid === actID) return name;
    }
    return actID;
  }

  function matchesSearch(t) {
    const q = state.filters.search.trim().toLowerCase();
    if (!q) return true;
    const fields = [
      t.id,
      t.ado_id ? `ado-${t.ado_id}` : "",
      t.title,
      t.status,
      t.display_status,
      t.ado_type,
      t.swimlane,
      t.parent_id,
      t.recurrence,
      t.body,
      ...(t.tags || []),
    ];
    return fields.some((f) => String(f || "").toLowerCase().includes(q));
  }

  function hasActiveFilters() {
    return (
      state.filters.search.trim() !== "" ||
      state.filters.adoType !== "all" ||
      state.filters.status !== "all" ||
      state.filters.swimlane !== "all" ||
      (state.view === "grid" && state.filters.scope !== "active")
    );
  }

  // --- Data Loading ---

  async function loadBoard(refreshEditor = false) {
    try {
      state.board = await api("/api/board");
      document.getElementById("app-version").textContent = state.board.app_version || "dev";
      const dd = state.board.data_dir || "";
      document.getElementById("data-dir").textContent = dd.split("/").slice(-2).join("/") || dd;
      document.getElementById("data-dir").title = dd;

      syncFilterDropdowns();
      renderAll();

      if (state.view === "reports") {
        await loadStandup();
      }
      if (refreshEditor && state.editorOpen && state.selectedID && !state.editorDirty) {
        await fetchTaskDetail(state.selectedID, state.editorTab);
      }
    } catch (err) {
      showToast(err.message, true);
    }
  }

  async function loadStandup() {
    try {
      state.standup = await api("/api/standup");
      if (state.view === "reports") renderReportsView();
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function syncFilterDropdowns() {
    const statusSel = document.getElementById("filter-status");
    let statusValues = [];
    if (state.view === "grid") {
      // Data Grid shows whatever raw status is on each item.
      const rawSet = new Set();
      for (const t of state.board?.tasks || []) {
        if (t.status) rawSet.add(t.status);
      }
      statusValues = Array.from(rawSet).sort((a, b) => a.localeCompare(b));
    } else {
      // Agile Board keeps status options strictly to the board columns.
      statusValues = getBoardColumns().map((c) => c.display);
    }
    statusSel.innerHTML = `<option value="all">All Statuses</option>` +
      statusValues.map((s) => `<option value="${escapeHTML(s)}">${escapeHTML(s)}</option>`).join("");
    if (state.filters.status !== "all" && !statusValues.some((v) => v.toLowerCase() === state.filters.status.toLowerCase())) {
      state.filters.status = "all";
    }
    statusSel.value = state.filters.status;

    const swimlanes = getAllSwimlanes();
    const laneSel = document.getElementById("filter-swimlane");
    laneSel.innerHTML = `<option value="all">All Swimlanes</option>` +
      swimlanes.map((s) => `<option value="${escapeHTML(s)}">${escapeHTML(s)}</option>`).join("");
    laneSel.value = swimlanes.includes(state.filters.swimlane) ? state.filters.swimlane : "all";
  }

  function renderAll() {
    if (!state.board) return;
    renderSidebar();
    renderCommandBar();
    document.getElementById("view-board").classList.toggle("hidden", state.view !== "board");
    document.getElementById("view-grid").classList.toggle("hidden", state.view !== "grid");
    document.getElementById("view-reports").classList.toggle("hidden", state.view !== "reports");

    if (state.view === "board") {
      renderAgileBoard();
    } else if (state.view === "grid") {
      renderDataGrid();
    } else {
      renderReportsView();
    }
    renderEditorModalVisibility();
  }

  // --- Sidebar ---

  function renderSidebar() {
    const tasks = state.board.tasks;
    const activeTasks = tasks.filter((t) => !t.is_template && !isArchiveStatus(t.status));
    const archivedTasks = tasks.filter((t) => !t.is_template && isArchiveStatus(t.status));
    const templates = tasks.filter((t) => t.is_template);

    document.getElementById("count-board").textContent = String(activeTasks.length);
    document.getElementById("count-grid").textContent = String(tasks.length);

    for (const v of ["board", "grid", "reports"]) {
      const btn = document.getElementById(`nav-${v}`);
      btn.classList.toggle("active", state.view === v);
      btn.setAttribute("aria-current", state.view === v ? "page" : "false");
    }

    const swimlanes = getAllSwimlanes();
    const scopeParts = [
      `<button class="scope-btn${state.filters.scope === "active" && state.filters.swimlane === "all" ? " active" : ""}" data-scope="active">
         <span class="scope-title">Active Tasks</span>
         <span class="scope-count">${activeTasks.length}</span>
       </button>`,
      `<button class="scope-btn${state.filters.scope === "archive" && state.filters.swimlane === "all" ? " active" : ""}" data-scope="archive">
         <span class="scope-title">Archive / Closed</span>
         <span class="scope-count">${archivedTasks.length}</span>
       </button>`,
      `<button class="scope-btn${state.filters.scope === "templates" && state.filters.swimlane === "all" ? " active" : ""}" data-scope="templates">
         <span class="scope-title">Recurring Templates</span>
         <span class="scope-count">${templates.length}</span>
       </button>`,
      `<button class="scope-btn${state.filters.scope === "all" && state.filters.swimlane === "all" ? " active" : ""}" data-scope="all">
         <span class="scope-title">All Items</span>
         <span class="scope-count">${tasks.length}</span>
       </button>`,
    ];

    if (swimlanes.length > 0) {
      scopeParts.push(`<div class="scope-divider">Swimlanes</div>`);
      for (const lane of swimlanes) {
        const cnt = tasks.filter((t) => t.swimlane === lane && !t.is_template).length;
        scopeParts.push(`
          <button class="scope-btn${state.filters.swimlane === lane ? " active" : ""}" data-lane-scope="${escapeHTML(lane)}">
            <span class="scope-title">${escapeHTML(lane)}</span>
            <span class="scope-count">${cnt}</span>
          </button>
        `);
      }
    }
    document.getElementById("sidebar-scope-list").innerHTML = scopeParts.join("");

    const sum = state.board.summary;
    document.getElementById("sidebar-telemetry").innerHTML = `
      <div class="telemetry-cell"><span class="telemetry-val">${formatHours(sum.day_seconds)}</span><span class="telemetry-lbl">Today</span></div>
      <div class="telemetry-cell"><span class="telemetry-val">${formatHours(sum.week_seconds)}</span><span class="telemetry-lbl">Week</span></div>
      <div class="telemetry-cell"><span class="telemetry-val">${activeTasks.length}</span><span class="telemetry-lbl">Active</span></div>
    `;
  }

  function renderCommandBar() {
    const heading = document.getElementById("view-heading");
    const subtitle = document.getElementById("view-subtitle");
    const controls = document.getElementById("command-bar-controls");

    if (state.view === "reports") {
      heading.textContent = "Time Summary & Standup";
      subtitle.textContent = `Today ${formatHours(state.board.summary.day_seconds)} · Week ${formatHours(state.board.summary.week_seconds)}`;
      controls.classList.add("hidden");
      return;
    }

    controls.classList.remove("hidden");
    if (state.view === "board") {
      heading.textContent = "Agile Board";
      const count = getBoardTasks().length;
      subtitle.textContent = `${count} tasks · drag cards between columns or use inline move`;
    } else {
      heading.textContent = "Data Grid";
      const count = getGridTasks().length;
      subtitle.textContent = `${count} of ${state.board.tasks.length} tasks`;
    }

    document.getElementById("search-input").value = state.filters.search;
    document.getElementById("filter-type").value = state.filters.adoType;
    document.getElementById("filter-status").value = state.filters.status;
    document.getElementById("filter-swimlane").value = state.filters.swimlane;
    document.getElementById("btn-clear-filters").classList.toggle("hidden", !hasActiveFilters());
  }

  // --- Filtering Helpers ---

  function applyCommonFilters(tasks, includeTemplates) {
    return tasks.filter((t) => {
      if (!includeTemplates && t.is_template) return false;
      if (state.filters.adoType !== "all") {
        const typ = t.ado_type || "Task";
        if (typ.toLowerCase() !== state.filters.adoType.toLowerCase()) return false;
      }
      if (state.filters.status !== "all") {
        const want = state.filters.status.toLowerCase();
        const disp = String(t.display_status || resolveDisplayStatus(t.status)).toLowerCase();
        const raw = String(t.status || "").toLowerCase();
        if (disp !== want && raw !== want) return false;
      }
      if (state.filters.swimlane !== "all") {
        if (t.swimlane !== state.filters.swimlane) return false;
      }
      return matchesSearch(t);
    });
  }

  function getBoardTasks() {
    let base = state.board.tasks.filter((t) => !t.is_template);
    if (state.filters.scope === "archive") {
      base = base.filter((t) => isArchiveStatus(t.status));
    } else if (state.filters.scope === "templates") {
      base = state.board.tasks.filter((t) => t.is_template);
    }
    return applyCommonFilters(base, state.filters.scope === "templates");
  }

  function getGridTasks() {
    let base = state.board.tasks;
    if (state.filters.scope === "active") {
      base = base.filter((t) => !t.is_template && !isArchiveStatus(t.status));
    } else if (state.filters.scope === "archive") {
      base = base.filter((t) => !t.is_template && isArchiveStatus(t.status));
    } else if (state.filters.scope === "templates") {
      base = base.filter((t) => t.is_template);
    }
    const filtered = applyCommonFilters(base, true);

    const { key, dir } = state.sort;
    const mult = dir === "asc" ? 1 : -1;
    filtered.sort((a, b) => {
      const va = a[key] ?? "";
      const vb = b[key] ?? "";
      if (typeof va === "number" && typeof vb === "number") {
        return (va - vb) * mult;
      }
      return String(va).localeCompare(String(vb), undefined, { numeric: true, sensitivity: "base" }) * mult;
    });
    return filtered;
  }

  // --- Agile Board View ---

  const CLOSED_BOARD_WINDOW_MS = 48 * 60 * 60 * 1000; // 48 hours

  function isWithinClosedWindow(task) {
    const ts = new Date(task.updated_at || task.created_at).getTime();
    if (Number.isNaN(ts)) return false;
    return Date.now() - ts <= CLOSED_BOARD_WINDOW_MS;
  }

  function renderAgileBoard() {
    const columns = getBoardColumns().map((c) => ({ ...c }));
    const moveChoices = getAvailableStatuses();
    const tasks = getBoardTasks();
    const primaryArchiveCol = columns.find((c) => c.is_archive);
    const limitClosedTo48h = state.filters.scope !== "archive";

    const byCol = new Map(columns.map((c) => [c.display.toLowerCase(), []]));
    let hiddenOldClosedCount = 0;

    for (const t of tasks) {
      const disp = String(t.display_status || resolveDisplayStatus(t.status));
      let matched = columns.find((c) => c.display.toLowerCase() === disp.toLowerCase());
      if (!matched && isArchiveStatus(t)) {
        matched = primaryArchiveCol;
      }
      if (!matched) {
        const extra = { display: disp, canonical_status: t.status || disp, is_archive: isArchiveStatus(t) };
        columns.push(extra);
        byCol.set(extra.display.toLowerCase(), []);
        matched = extra;
      }
      if (matched.is_archive && limitClosedTo48h && !isWithinClosedWindow(t)) {
        hiddenOldClosedCount++;
        continue;
      }
      byCol.get(matched.display.toLowerCase()).push(t);
    }

    const html = columns
      .map((col) => {
        const colStatus = col.display;
        const colTasks = byCol.get(colStatus.toLowerCase()) || [];
        let dotClass = "col-dot";
        if (col.is_archive || isArchiveStatus(colStatus)) dotClass += " col-dot-archive";
        else if (isBlockedStatus(colStatus)) dotClass += " col-dot-blocked";
        else if (colStatus.toLowerCase() === "backlog" || colStatus.toLowerCase() === "new") dotClass += " col-dot-backlog";
        else dotClass += " col-dot-active";

        const cardsHTML =
          colTasks.length === 0
            ? `<div class="col-empty">${col.is_archive && limitClosedTo48h ? "No tasks closed in past 48h" : "Drop task here"}</div>`
            : colTasks
                .map((t) => {
                  const isSelected = state.selectedID === t.id;
                  const taskDisp = String(t.display_status || resolveDisplayStatus(t.status));
                  const moveOptions = moveChoices
                    .map((opt) => {
                      const selected = opt.display.toLowerCase() === taskDisp.toLowerCase() ||
                        opt.canonical_status.toLowerCase() === String(t.status).toLowerCase();
                      return `<option value="${escapeHTML(opt.canonical_status)}"${selected ? " selected" : ""}>${escapeHTML(opt.display)}</option>`;
                    })
                    .join("");
                  const aliasTitle = t.display_status && t.display_status.toLowerCase() !== String(t.status).toLowerCase()
                    ? ` title="ADO state: ${escapeHTML(t.status)}"`
                    : "";
                  return `
                    <article class="task-card${isSelected ? " selected" : ""}"
                             draggable="true"
                             data-task-id="${escapeHTML(t.id)}"${aliasTitle}>
                      <div class="card-top">
                        <div class="card-ids">
                          <span class="id-chip">${escapeHTML(t.id)}</span>
                          ${t.ado_id != null ? `<span class="ado-chip">ADO-${t.ado_id}</span>` : ""}
                        </div>
                        ${t.story_points != null ? `<span class="meta-chip">${t.story_points} pts</span>` : ""}
                      </div>
                      <div class="card-title">${t.recurrence ? "↻ " : ""}${escapeHTML(t.title)}</div>
                      <div class="card-meta">
                        ${t.ado_type ? `<span class="${typeChipClass(t.ado_type)}">${escapeHTML(t.ado_type)}</span>` : ""}
                        ${t.swimlane ? `<span class="meta-chip">${escapeHTML(t.swimlane)}</span>` : ""}
                        ${t.total_seconds > 0 ? `<span class="meta-chip chip-time">◷ ${formatHours(t.total_seconds)}</span>` : ""}
                        ${t.unsynced_seconds > 0 ? `<span class="meta-chip chip-unsynced" title="Unsynced time">+${formatDuration(t.unsynced_seconds)} unsynced</span>` : ""}
                        ${t.parent_id ? `<span class="meta-chip" title="Parent task">↳ ${escapeHTML(t.parent_id)}</span>` : ""}
                        ${(t.tags || []).map((tag) => `<span class="meta-chip">#${escapeHTML(tag)}</span>`).join("")}
                      </div>
                      <div class="card-footer">
                        <div class="card-footer-left">
                          <button type="button" class="cmd-btn cmd-subtle cmd-sm" data-open-task="${escapeHTML(t.id)}">View</button>
                          <button type="button" class="cmd-btn cmd-subtle cmd-sm" data-quick-log="${escapeHTML(t.id)}">+ Time</button>
                        </div>
                        <select class="card-move-select" data-move-task="${escapeHTML(t.id)}" aria-label="Move ${escapeHTML(t.id)} to column">
                          ${moveOptions}
                        </select>
                      </div>
                    </article>
                  `;
                })
                .join("");

        const archiveNotice =
          col.is_archive && limitClosedTo48h && hiddenOldClosedCount > 0
            ? `<button type="button" class="col-archive-note" data-open-archive-grid="true">
                 Showing last 48h · ${hiddenOldClosedCount} older in Archive →
               </button>`
            : "";

        return `
          <div class="kanban-col" data-drop-status="${escapeHTML(col.canonical_status)}" data-drop-display="${escapeHTML(colStatus)}">
            <div class="kanban-col-header">
              <div class="kanban-col-title" title="${col.canonical_status !== colStatus ? `Raw state: ${escapeHTML(col.canonical_status)}` : escapeHTML(colStatus)}">
                <span class="${dotClass}"></span>
                <span>${escapeHTML(colStatus)}</span>
                ${col.is_archive && limitClosedTo48h ? `<span class="col-window-tag">48h</span>` : ""}
              </div>
              <span class="col-count">${colTasks.length}</span>
            </div>
            <div class="kanban-col-body">${cardsHTML}${archiveNotice}</div>
          </div>
        `;
      })
      .join("");

    document.getElementById("kanban-columns").innerHTML = html;
    bindDragAndDrop();
  }

  function bindDragAndDrop() {
    document.querySelectorAll(".task-card[draggable='true']").forEach((card) => {
      card.addEventListener("dragstart", (e) => {
        if (e.target.closest("select, button")) {
          e.preventDefault();
          return;
        }
        state.dragTaskID = card.getAttribute("data-task-id");
        card.classList.add("dragging");
        if (e.dataTransfer) {
          e.dataTransfer.effectAllowed = "move";
          e.dataTransfer.setData("text/plain", state.dragTaskID);
        }
      });
      card.addEventListener("dragend", () => {
        card.classList.remove("dragging");
        state.dragTaskID = null;
        document.querySelectorAll(".kanban-col.drag-over").forEach((c) => c.classList.remove("drag-over"));
      });
    });

    document.querySelectorAll(".kanban-col[data-drop-status]").forEach((col) => {
      col.addEventListener("dragover", (e) => {
        e.preventDefault();
        if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
        col.classList.add("drag-over");
      });
      col.addEventListener("dragleave", (e) => {
        if (!col.contains(e.relatedTarget)) {
          col.classList.remove("drag-over");
        }
      });
      col.addEventListener("drop", async (e) => {
        e.preventDefault();
        col.classList.remove("drag-over");
        const taskID = state.dragTaskID || (e.dataTransfer ? e.dataTransfer.getData("text/plain") : "");
        const targetStatus = col.getAttribute("data-drop-status");
        const targetDisplay = col.getAttribute("data-drop-display") || targetStatus;
        if (!taskID || !targetStatus) return;
        const task = state.board.tasks.find((t) => t.id === taskID);
        if (!task) return;
        const curDisp = String(task.display_status || resolveDisplayStatus(task.status));
        if (curDisp.toLowerCase() === targetDisplay.toLowerCase() || String(task.status).toLowerCase() === targetStatus.toLowerCase()) return;
        await moveTaskToStatus(taskID, targetStatus);
      });
    });
  }

  function handleAutoSyncFeedback(actionSummary, dto) {
    const sync = dto?.auto_sync;
    if (!sync || sync.skipped) {
      showToast(actionSummary);
      return;
    }
    if (sync.conflicts && sync.conflicts.length > 0) {
      showToast(`${actionSummary} — ADO conflict detected`, true);
      showConflictModal(sync.conflicts, sync.logs || []);
      return;
    }
    if (sync.error) {
      showToast(`${actionSummary} (saved locally; ADO push failed: ${sync.error})`, true);
      return;
    }
    if (sync.pushed) {
      const adoSuffix = dto.ado_id != null ? ` · synced ADO-${dto.ado_id}` : " · pushed to ADO";
      showToast(`${actionSummary}${adoSuffix}`);
      return;
    }
    showToast(actionSummary);
  }

  async function moveTaskToStatus(taskID, newStatus) {
    try {
      const updated = await api(`/api/tasks/${encodeURIComponent(taskID)}/status`, {
        method: "PATCH",
        body: JSON.stringify({ status: newStatus }),
      });
      const label = updated.display_status && updated.display_status !== updated.status
        ? `${updated.display_status} (${updated.status})`
        : updated.status;
      await loadBoard(true);
      handleAutoSyncFeedback(`Moved ${updated.id} → ${label}`, updated);
    } catch (err) {
      showToast(err.message, true);
      await loadBoard(false);
    }
  }

  // --- Data Grid View ---

  function renderDataGrid() {
    const tasks = state.board.tasks;
    const activeCount = tasks.filter((t) => !t.is_template && !isArchiveStatus(t.status)).length;
    const archCount = tasks.filter((t) => !t.is_template && isArchiveStatus(t.status)).length;
    const tmplCount = tasks.filter((t) => t.is_template).length;

    const pills = [
      { id: "active", label: "Active", count: activeCount },
      { id: "archive", label: "Archive", count: archCount },
      { id: "templates", label: "Templates", count: tmplCount },
      { id: "all", label: "All Tasks", count: tasks.length },
    ];
    document.getElementById("grid-scope-pills").innerHTML = pills
      .map(
        (p) => `
      <button class="type-pill-btn${state.filters.scope === p.id ? " active" : ""}" data-scope="${p.id}" role="tab" aria-selected="${state.filters.scope === p.id}">
        <span>${p.label}</span>
        <span class="type-pill-count">${p.count}</span>
      </button>`
      )
      .join("");

    document.querySelectorAll(".data-grid thead th[data-sort]").forEach((th) => {
      const k = th.getAttribute("data-sort");
      th.classList.toggle("sorted", state.sort.key === k);
      const base = th.textContent.replace(/ [▲▼]$/, "");
      th.textContent = state.sort.key === k ? `${base} ${state.sort.dir === "asc" ? "▲" : "▼"}` : base;
    });

    const rows = getGridTasks();
    const tbody = document.getElementById("grid-tbody");
    if (rows.length === 0) {
      tbody.innerHTML = `<tr class="grid-empty-row"><td colspan="11">No tasks match the current filters.</td></tr>`;
      return;
    }

    tbody.innerHTML = rows
      .map((t) => {
        const isSelected = state.selectedID === t.id;
        const subParts = [];
        if (t.parent_id) subParts.push(`parent: ${t.parent_id}`);
        if ((t.tags || []).length) subParts.push(t.tags.map((x) => `#${x}`).join(" "));
        return `
          <tr class="${isSelected ? "selected" : ""}">
            <td><span class="id-chip">${escapeHTML(t.id)}</span></td>
            <td class="mono-cell">${t.ado_id != null ? `<span class="ado-chip">ADO-${t.ado_id}</span>` : "—"}</td>
            <td>${t.ado_type ? `<span class="${typeChipClass(t.ado_type)}">${escapeHTML(t.ado_type)}</span>` : `<span class="mono-cell">Task</span>`}</td>
            <td class="grid-title-cell">
              <div class="grid-title-main" title="${escapeHTML(t.title)}">${escapeHTML(t.title)}</div>
              ${subParts.length ? `<div class="grid-title-sub">${escapeHTML(subParts.join(" · "))}</div>` : ""}
            </td>
            <td><span class="${statusBadgeClass(t.status)}">${escapeHTML(t.status)}</span></td>
            <td class="mono-cell">${t.story_points != null ? t.story_points : "—"}</td>
            <td class="mono-cell">${t.swimlane ? escapeHTML(t.swimlane) : "—"}</td>
            <td class="mono-cell">${formatHours(t.total_seconds)}${t.unsynced_seconds > 0 ? ` <span class="chip-unsynced">(*)</span>` : ""}</td>
            <td class="mono-cell">${t.recurrence ? escapeHTML(t.recurrence) : "—"}</td>
            <td class="mono-cell" title="${escapeHTML(formatDateFull(t.updated_at))}">${escapeHTML(formatDateShort(t.updated_at))}</td>
            <td><button type="button" class="cmd-btn cmd-subtle cmd-sm" data-open-task="${escapeHTML(t.id)}">View</button></td>
          </tr>
        `;
      })
      .join("");
  }

  // --- Summary & Standup View ---

  function renderReportsView() {
    const sum = state.board.summary;
    const breakdown = sum.today_breakdown || [];
    const standupMD = state.standup ? state.standup.markdown : "Loading standup report...";
    const standupPath = state.standup ? state.standup.path : "";

    document.getElementById("reports-container").innerHTML = `
      <div class="stat-cards">
        <div class="stat-card"><div class="stat-card-label">Today</div><div class="stat-card-val">${formatHours(sum.day_seconds)}</div></div>
        <div class="stat-card"><div class="stat-card-label">This Week</div><div class="stat-card-val">${formatHours(sum.week_seconds)}</div></div>
        <div class="stat-card"><div class="stat-card-label">This Month</div><div class="stat-card-val">${formatHours(sum.month_seconds)}</div></div>
        <div class="stat-card"><div class="stat-card-label">This Year</div><div class="stat-card-val">${formatHours(sum.year_seconds)}</div></div>
      </div>

      <div class="report-panel">
        <div class="report-panel-header">
          <h2>Today's Breakdown</h2>
          <span class="mono-cell">${breakdown.length} task${breakdown.length === 1 ? "" : "s"} logged today</span>
        </div>
        ${
          breakdown.length === 0
            ? `<p class="sidecar-note">No time logged yet today.</p>`
            : `<table class="data-grid">
                <thead><tr><th>ID</th><th>ADO #</th><th>Type</th><th>Title</th><th>Time Today</th></tr></thead>
                <tbody>${breakdown
                  .map(
                    (b) => `
                  <tr data-open-task="${escapeHTML(b.id)}">
                    <td><span class="id-chip">${escapeHTML(b.id)}</span></td>
                    <td class="mono-cell">${b.ado_id != null ? `ADO-${b.ado_id}` : "—"}</td>
                    <td class="mono-cell">${escapeHTML(b.ado_type)}</td>
                    <td class="grid-title-main">${escapeHTML(b.title)}</td>
                    <td class="mono-cell">${formatHours(b.seconds)}</td>
                  </tr>`
                  )
                  .join("")}</tbody>
              </table>`
        }
      </div>

      <div class="report-panel">
        <div class="report-panel-header">
          <div>
            <h2>Daily Standup Report</h2>
            <p class="sidecar-note">${escapeHTML(standupPath)}</p>
          </div>
          <div class="editor-footer-right">
            <button type="button" class="cmd-btn cmd-sm" id="btn-copy-standup">Copy Markdown</button>
            <button type="button" class="cmd-btn cmd-primary cmd-sm" id="btn-save-standup">Save Report</button>
          </div>
        </div>
        <pre class="standup-pre">${escapeHTML(standupMD)}</pre>
      </div>
    `;

    document.getElementById("btn-copy-standup")?.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(standupMD);
        showToast("Standup Markdown copied");
      } catch {
        showToast("Clipboard unavailable", true);
      }
    });

    document.getElementById("btn-save-standup")?.addEventListener("click", async () => {
      try {
        const res = await api("/api/standup/save", { method: "POST" });
        state.standup = res;
        showToast(`Saved standup report to ${res.path}`);
        renderReportsView();
      } catch (err) {
        showToast(err.message, true);
      }
    });
  }

  // --- Unsaved-Change Guard ---

  function guardUnsavedChanges(onProceed) {
    if (!state.editorOpen || !state.editorDirty) {
      onProceed();
      return;
    }
    openModal(
      "Unsaved Changes",
      `<p>You have unsaved edits in the task editor. Discard them and continue?</p>
       <div class="modal-actions">
         <button type="button" class="cmd-btn" id="confirm-keep">Keep Editing</button>
         <button type="button" class="cmd-btn cmd-danger" id="confirm-discard">Discard Changes</button>
       </div>`
    );
    document.getElementById("confirm-keep").addEventListener("click", closeModal);
    document.getElementById("confirm-discard").addEventListener("click", () => {
      closeModal();
      state.editorDirty = false;
      onProceed();
    });
  }

  window.addEventListener("beforeunload", (e) => {
    if (state.editorOpen && state.editorDirty) {
      e.preventDefault();
      e.returnValue = "";
    }
  });

  // --- Item Editor Drawer ---

  async function openEditor(taskID, tab = "edit") {
    guardUnsavedChanges(async () => {
      state.selectedID = taskID;
      state.editorOpen = true;
      state.editorTab = tab;
      state.editorError = "";
      state.editorDirty = false;
      state.detail = null;
      renderAll();
      renderEditorContent();
      await fetchTaskDetail(taskID, tab);
    });
  }

  function closeEditor() {
    guardUnsavedChanges(() => {
      state.editorOpen = false;
      state.editorDirty = false;
      state.editorError = "";
      renderAll();
    });
  }

  async function fetchTaskDetail(taskID, tab = "edit") {
    try {
      state.detail = await api(`/api/tasks/${encodeURIComponent(taskID)}`);
      state.editorTab = tab;
      state.editorError = "";
      state.editorDirty = false;
      renderEditorContent();
    } catch (err) {
      state.editorOpen = false;
      state.detail = null;
      showToast(err.message, true);
      renderAll();
    }
  }

  function renderEditorModalVisibility() {
    document.getElementById("editor-modal")?.classList.toggle("hidden", !state.editorOpen);
  }

  function getActiveEditorFormSnapshot() {
    const form = document.getElementById("active-editor-form");
    if (!form) return null;
    const fd = new FormData(form);
    return JSON.stringify(Array.from(fd.entries()).map(([k, v]) => [k, String(v)]));
  }

  function updateDirtyState() {
    const now = getActiveEditorFormSnapshot();
    const dirty = state.editorBaseline !== null && now !== null && now !== state.editorBaseline;
    if (dirty !== state.editorDirty) {
      state.editorDirty = dirty;
      const pill = document.getElementById("editor-dirty-pill");
      if (pill) pill.classList.toggle("hidden", !dirty);
    }
  }

  function renderEditorContent() {
    renderEditorModalVisibility();
    const container = document.getElementById("editor-content");
    if (!state.editorOpen || !state.detail) {
      container.innerHTML = "";
      return;
    }

    const t = state.detail.task;
    const statusOptions = [...getAvailableStatuses()];
    if (t.status && !statusOptions.some((o) => o.canonical_status.toLowerCase() === String(t.status).toLowerCase())) {
      statusOptions.push({ display: t.display_status || resolveDisplayStatus(t.status), canonical_status: t.status, is_archive: t.is_archived });
    }
    const swimlanes = getAllSwimlanes();
    const otherTasks = state.board.tasks.filter((x) => x.id !== t.id && !x.is_template);
    const subtasks = state.board.tasks.filter((x) => x.parent_id === t.id);

    let bodyHTML = "";
    let footerRight = `<button type="button" class="cmd-btn" id="btn-editor-cancel">Close</button>`;

    if (state.editorTab === "edit") {
      const typeOpts = ADO_TYPES.includes(t.ado_type) || !t.ado_type ? ADO_TYPES : [t.ado_type, ...ADO_TYPES];
      const recurOpts = RECURRENCES.includes(t.recurrence) ? RECURRENCES : [t.recurrence, ...RECURRENCES];
      const laneOpts = ["", ...swimlanes];
      if (t.swimlane && !laneOpts.includes(t.swimlane)) laneOpts.push(t.swimlane);

      bodyHTML = `
        <div id="editor-error-slot">${state.editorError ? `<div class="editor-error-banner">${escapeHTML(state.editorError)}</div>` : ""}</div>
        <div class="meta-strip">
          <div class="meta-kv"><label>ID</label><span>${escapeHTML(t.id)}</span></div>
          <div class="meta-kv"><label>ADO Work Item</label><span>${t.ado_id != null ? `ADO-${t.ado_id} (rev ${t.ado_rev})` : "Local only"}</span></div>
          <div class="meta-kv"><label>Time Tracked</label><span>${formatHours(t.total_seconds)} (${formatHours(t.unsynced_seconds)} unsynced)</span></div>
          <div class="meta-kv"><label>Updated</label><span>${escapeHTML(formatDateFull(t.updated_at))}</span></div>
          <div class="meta-kv"><label>Created</label><span>${escapeHTML(formatDateFull(t.created_at))}</span></div>
          <div class="meta-kv"><label>File Path</label><span>${escapeHTML(state.detail.path || "")}</span></div>
        </div>
        <form id="active-editor-form" class="form-stack" novalidate>
          <div class="field" data-field="title">
            <label for="ed-title">Title *</label>
            <input id="ed-title" type="text" name="title" required value="${escapeHTML(t.title)}">
            <span class="field-error hidden"></span>
          </div>
          <div class="form-row-3">
            <div class="field" data-field="status">
              <label for="ed-status">Status *</label>
              <select id="ed-status" name="status">
                ${statusOptions.map((opt) => `<option value="${escapeHTML(opt.canonical_status)}"${opt.canonical_status.toLowerCase() === String(t.status).toLowerCase() ? " selected" : ""}>${escapeHTML(statusOptionLabel(opt))}</option>`).join("")}
              </select>
            </div>
            <div class="field" data-field="ado_type">
              <label for="ed-type">ADO Type</label>
              <select id="ed-type" name="ado_type">
                <option value="">(None)</option>
                ${typeOpts.map((tp) => `<option value="${escapeHTML(tp)}"${tp === t.ado_type ? " selected" : ""}>${escapeHTML(tp)}</option>`).join("")}
              </select>
            </div>
            <div class="field" data-field="story_points">
              <label for="ed-points">Story Points</label>
              <input id="ed-points" class="mono-input" type="number" step="0.5" min="0" name="story_points" value="${t.story_points != null ? escapeHTML(String(t.story_points)) : ""}" placeholder="—">
              <span class="field-error hidden"></span>
            </div>
          </div>
          <div class="form-row">
            <div class="field" data-field="swimlane">
              <label for="ed-lane">Swimlane</label>
              <select id="ed-lane" name="swimlane">
                ${laneOpts.map((l) => `<option value="${escapeHTML(l)}"${l === t.swimlane ? " selected" : ""}>${l ? escapeHTML(l) : "(None)"}</option>`).join("")}
              </select>
            </div>
            <div class="field" data-field="recurrence">
              <label for="ed-recur">Recurrence</label>
              <select id="ed-recur" name="recurrence">
                ${recurOpts.map((r) => `<option value="${escapeHTML(r)}"${r === t.recurrence ? " selected" : ""}>${r ? escapeHTML(r) : "(None)"}</option>`).join("")}
              </select>
            </div>
          </div>
          <div class="field" data-field="parent_id">
            <label for="ed-parent">Parent Task / Story</label>
            <select id="ed-parent" name="parent_id">
              <option value="">(None)</option>
              ${otherTasks.map((ot) => `<option value="${escapeHTML(ot.id)}"${ot.id === t.parent_id ? " selected" : ""}>${escapeHTML(ot.id)} — ${escapeHTML(ot.title)}</option>`).join("")}
            </select>
          </div>
          <div class="field" data-field="tags">
            <label for="ed-tags">Tags (comma-separated)</label>
            <input id="ed-tags" class="mono-input" type="text" name="tags" value="${escapeHTML((t.tags || []).join(", "))}">
          </div>
        </form>
        ${
          subtasks.length > 0
            ? `<div class="readonly-links">
                <div class="readonly-links-title">Child Tasks (${subtasks.length})</div>
                <div class="readonly-links-list">
                  ${subtasks
                    .map(
                      (st) => `<button type="button" class="readonly-link-btn" data-open-task="${escapeHTML(st.id)}">
                        <span>${escapeHTML(st.title)} <span class="id-chip">${escapeHTML(st.id)}</span></span>
                        <span class="${statusBadgeClass(st.status)}">${escapeHTML(st.display_status || st.status)}</span>
                      </button>`
                    )
                    .join("")}
                </div>
              </div>`
            : ""
        }
      `;
      footerRight = `
        <button type="button" class="cmd-btn" id="btn-editor-cancel">Cancel</button>
        <button type="button" class="cmd-btn cmd-primary" id="btn-editor-save">Save Changes</button>
      `;
    } else if (state.editorTab === "body") {
      bodyHTML = `
        <div id="editor-error-slot">${state.editorError ? `<div class="editor-error-banner">${escapeHTML(state.editorError)}</div>` : ""}</div>
        <p class="sidecar-note">Markdown Body (supports # Description and # Acceptance Criteria headers for ADO sync)</p>
        <form id="active-editor-form" class="form-stack">
          <div class="field">
            <label for="ed-body">Markdown Content</label>
            <textarea id="ed-body" name="body" class="md-editor">${escapeHTML(t.body || "")}</textarea>
          </div>
        </form>
      `;
      footerRight = `
        <button type="button" class="cmd-btn" id="btn-editor-cancel">Cancel</button>
        <button type="button" class="cmd-btn cmd-primary" id="btn-editor-save">Save Markdown</button>
      `;
    } else if (state.editorTab === "logs") {
      const activities = Object.keys(state.board.config.activities || {}).sort();
      const todayISO = new Date().toISOString().slice(0, 10);
      const logs = [...(t.time_logs || [])].reverse();
      bodyHTML = `
        <div id="editor-error-slot">${state.editorError ? `<div class="editor-error-banner">${escapeHTML(state.editorError)}</div>` : ""}</div>
        <form id="form-log-time" class="form-stack" novalidate>
          <div class="form-row-3">
            <div class="field" data-field="duration">
              <label for="log-dur">Duration *</label>
              <input id="log-dur" class="mono-input" type="text" name="duration" placeholder="30m, 1.5h" required>
              <span class="field-error hidden"></span>
            </div>
            <div class="field">
              <label for="log-act">Activity</label>
              <select id="log-act" name="activity">
                <option value="Default">Default</option>
                ${activities.map((a) => `<option value="${escapeHTML(a)}">${escapeHTML(a)}</option>`).join("")}
              </select>
            </div>
            <div class="field">
              <label for="log-date">Date</label>
              <input id="log-date" class="mono-input" type="date" name="date" value="${todayISO}">
            </div>
          </div>
          <div><button type="submit" class="cmd-btn cmd-primary cmd-sm">+ Log Time Entry</button></div>
        </form>
        <div class="readonly-links-title">Logged Entries (${logs.length}) · Total ${formatHours(t.total_seconds)}</div>
        ${
          logs.length === 0
            ? `<p class="sidecar-note">No time log entries recorded yet.</p>`
            : `<div class="history-list">${logs
                .map(
                  (l) => `
                <div class="history-card">
                  <div class="history-top">
                    <span class="history-hash">${formatDuration(l.seconds)}</span>
                    <span class="meta-chip">${escapeHTML(getActivityName(l.activity_id))}</span>
                    <span class="meta-chip ${l.synced ? "chip-story" : "chip-unsynced"}">${l.synced ? "Synced" : "Local"}</span>
                    <span class="history-time">${escapeHTML(formatDateFull(l.timestamp))}</span>
                  </div>
                </div>`
                )
                .join("")}</div>`
        }
      `;
    } else if (state.editorTab === "history") {
      const commits = state.detail.git_history || [];
      bodyHTML =
        commits.length === 0
          ? `<p class="sidecar-note">No git revision history found for this task file yet.</p>`
          : `<div class="history-list">${commits
              .map(
                (c) => `
              <div class="history-card">
                <div class="history-top">
                  <span class="history-hash">${escapeHTML(c.hash)}</span>
                  <span class="history-time">${escapeHTML(formatDateFull(c.date))}</span>
                </div>
                <div>${escapeHTML(c.message)}</div>
              </div>`
              )
              .join("")}</div>`;
    }

    container.innerHTML = `
      <div class="editor-header">
        <div>
          <div class="editor-header-meta">
            <span class="id-chip">${escapeHTML(t.id)}</span>
            ${t.ado_id != null ? `<span class="ado-chip">ADO-${t.ado_id}</span>` : ""}
            <span id="editor-dirty-pill" class="dirty-pill hidden">Unsaved</span>
          </div>
          <h2 class="editor-heading">${escapeHTML(t.title)}</h2>
        </div>
        <button type="button" class="icon-btn" id="btn-editor-x" aria-label="Close editor">✕</button>
      </div>
      <div class="editor-tabs">
        <button class="editor-tab${state.editorTab === "edit" ? " active" : ""}" data-editor-tab="edit">Edit Fields</button>
        <button class="editor-tab${state.editorTab === "body" ? " active" : ""}" data-editor-tab="body">Body (.md)</button>
        <button class="editor-tab${state.editorTab === "logs" ? " active" : ""}" data-editor-tab="logs">Time (${(t.time_logs || []).length})</button>
        <button class="editor-tab${state.editorTab === "history" ? " active" : ""}" data-editor-tab="history">Git History (${(state.detail.git_history || []).length})</button>
      </div>
      <div class="editor-body">${bodyHTML}</div>
      <div class="editor-footer">
        <div class="editor-footer-left">
          <button type="button" class="cmd-btn cmd-danger cmd-sm" id="btn-editor-delete">Delete</button>
          ${t.is_backlog ? `<button type="button" class="cmd-btn cmd-cyan cmd-sm" id="btn-editor-start">Start Today</button>` : ""}
          ${!t.is_template ? `<button type="button" class="cmd-btn cmd-sm" id="btn-editor-push" title="Push this task to ADO/7pace">↑ Push</button>` : ""}
        </div>
        <div class="editor-footer-right">${footerRight}</div>
      </div>
    `;

    wireEditorEvents(t.id);
  }

  function setEditorError(msg) {
    state.editorError = msg;
    const slot = document.getElementById("editor-error-slot");
    if (slot) {
      slot.innerHTML = msg ? `<div class="editor-error-banner">${escapeHTML(msg)}</div>` : "";
    }
  }

  function clearFieldErrors(form) {
    form.querySelectorAll(".field.invalid").forEach((el) => el.classList.remove("invalid"));
    form.querySelectorAll(".field-error").forEach((el) => {
      el.textContent = "";
      el.classList.add("hidden");
    });
  }

  function setFieldError(form, fieldName, msg) {
    const wrap = form.querySelector(`.field[data-field="${fieldName}"]`);
    if (!wrap) return;
    wrap.classList.add("invalid");
    const errEl = wrap.querySelector(".field-error");
    if (errEl) {
      errEl.textContent = msg;
      errEl.classList.remove("hidden");
    }
  }

  function wireEditorEvents(taskID) {
    const form = document.getElementById("active-editor-form");
    state.editorBaseline = getActiveEditorFormSnapshot();
    state.editorDirty = false;

    if (form) {
      form.addEventListener("input", updateDirtyState);
      form.addEventListener("change", updateDirtyState);
      form.addEventListener("submit", (e) => {
        e.preventDefault();
        saveEditor(taskID);
      });
    }

    document.getElementById("btn-editor-cancel")?.addEventListener("click", closeEditor);
    document.getElementById("btn-editor-x")?.addEventListener("click", closeEditor);
    document.getElementById("btn-editor-save")?.addEventListener("click", () => saveEditor(taskID));

    document.getElementById("form-log-time")?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const lf = e.target;
      clearFieldErrors(lf);
      setEditorError("");
      const fd = new FormData(lf);
      const duration = String(fd.get("duration") || "").trim();
      if (!duration) {
        setFieldError(lf, "duration", "Enter a duration (e.g. 30m or 1.5h).");
        return;
      }
      try {
        await api(`/api/tasks/${encodeURIComponent(taskID)}/logs`, {
          method: "POST",
          body: JSON.stringify({
            duration,
            activity: fd.get("activity"),
            date: fd.get("date"),
          }),
        });
        showToast(`Logged ${duration} to ${taskID}`);
        await loadBoard(true);
        await fetchTaskDetail(taskID, "logs");
      } catch (err) {
        setEditorError(err.message);
      }
    });

    document.getElementById("btn-editor-start")?.addEventListener("click", async () => {
      try {
        await api(`/api/tasks/${encodeURIComponent(taskID)}/start`, { method: "POST" });
        state.editorDirty = false;
        state.editorOpen = false;
        state.selectedID = null;
        showToast(`Moved ${taskID} to today's list`);
        await loadBoard(false);
      } catch (err) {
        setEditorError(err.message);
      }
    });

    document.getElementById("btn-editor-push")?.addEventListener("click", () => {
      runSyncAction(`/api/sync/push/${encodeURIComponent(taskID)}`, `Push Task ${taskID}`);
    });

    document.getElementById("btn-editor-delete")?.addEventListener("click", () => {
      openModal(
        `Delete task ${taskID}?`,
        `<p>This will permanently remove <code>${escapeHTML(taskID)}.md</code> from the store and commit the deletion.</p>
         <div class="modal-actions">
           <button type="button" class="cmd-btn" id="del-cancel">Cancel</button>
           <button type="button" class="cmd-btn cmd-danger" id="del-confirm">Delete Task</button>
         </div>`
      );
      document.getElementById("del-cancel").addEventListener("click", closeModal);
      document.getElementById("del-confirm").addEventListener("click", async () => {
        closeModal();
        try {
          await api(`/api/tasks/${encodeURIComponent(taskID)}`, { method: "DELETE" });
          state.editorDirty = false;
          state.editorOpen = false;
          state.selectedID = null;
          state.detail = null;
          showToast(`Deleted task ${taskID}`);
          await loadBoard(false);
        } catch (err) {
          setEditorError(err.message);
          showToast(err.message, true);
        }
      });
    });
  }

  async function saveEditor(taskID) {
    if (state.saving) return;
    const form = document.getElementById("active-editor-form");
    if (!form) return;
    clearFieldErrors(form);
    setEditorError("");

    const fd = new FormData(form);
    const saveBtn = document.getElementById("btn-editor-save");

    try {
      if (state.editorTab === "body") {
        state.saving = true;
        if (saveBtn) saveBtn.disabled = true;
        await api(`/api/tasks/${encodeURIComponent(taskID)}`, {
          method: "PUT",
          body: JSON.stringify({ body: String(fd.get("body") ?? "") }),
        });
        state.editorDirty = false;
        showToast("Saved task Markdown body");
        await loadBoard(true);
        await fetchTaskDetail(taskID, "body");
        return;
      }

      let hasErr = false;
      const title = String(fd.get("title") || "").trim();
      if (!title) {
        setFieldError(form, "title", "Title is required.");
        hasErr = true;
      }

      const rawPts = String(fd.get("story_points") || "").trim();
      let storyPoints = null;
      let clearStoryPoints = false;
      if (rawPts === "") {
        clearStoryPoints = true;
      } else {
        const parsed = Number(rawPts);
        if (Number.isNaN(parsed) || parsed < 0) {
          setFieldError(form, "story_points", "Must be a non-negative number.");
          hasErr = true;
        } else {
          storyPoints = parsed;
        }
      }

      if (hasErr) {
        setEditorError("Please fix the highlighted validation errors before saving.");
        return;
      }

      const tags = String(fd.get("tags") || "")
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);

      const payload = {
        title,
        status: String(fd.get("status") || "").trim(),
        ado_type: String(fd.get("ado_type") || "").trim(),
        swimlane: String(fd.get("swimlane") || "").trim(),
        recurrence: String(fd.get("recurrence") || "").trim(),
        parent_id: String(fd.get("parent_id") || "").trim(),
        tags,
        clear_story_points: clearStoryPoints,
      };
      if (storyPoints !== null) {
        payload.story_points = storyPoints;
      }

      state.saving = true;
      if (saveBtn) saveBtn.disabled = true;
      await api(`/api/tasks/${encodeURIComponent(taskID)}`, {
        method: "PUT",
        body: JSON.stringify(payload),
      });
      state.editorDirty = false;
      showToast(`Saved task ${taskID}`);
      await loadBoard(true);
      await fetchTaskDetail(taskID, "edit");
    } catch (err) {
      setEditorError(`Save failed: ${err.message}`);
      showToast(err.message, true);
    } finally {
      state.saving = false;
      if (saveBtn) saveBtn.disabled = false;
    }
  }

  // --- Create Task & Sync Modals ---

  function openModal(title, html) {
    document.getElementById("modal-title").textContent = title;
    document.getElementById("modal-body").innerHTML = html;
    document.getElementById("modal-backdrop").classList.remove("hidden");
  }

  function closeModal() {
    document.getElementById("modal-backdrop").classList.add("hidden");
    document.getElementById("modal-body").innerHTML = "";
  }

  function openCreateTaskModal() {
    const statusOptions = getAvailableStatuses();
    const swimlanes = getAllSwimlanes();
    const defaultLane = state.filters.swimlane !== "all" ? state.filters.swimlane : (state.board.config.default_swimlane || "");
    const parents = state.board.tasks.filter((t) => !t.is_template);

    openModal(
      "Create Task",
      `<div id="modal-error"></div>
      <form id="form-create-task" class="form-stack" novalidate>
        <div class="field">
          <label>Title *</label>
          <input type="text" name="title" required placeholder="Upgrade Redis Cluster">
        </div>
        <div class="form-row-3">
          <div class="field">
            <label>Status</label>
            <select name="status">${statusOptions.map((opt) => `<option value="${escapeHTML(opt.canonical_status)}"${opt.display.toLowerCase() === "new" ? " selected" : ""}>${escapeHTML(statusOptionLabel(opt))}</option>`).join("")}</select>
          </div>
          <div class="field">
            <label>ADO Type</label>
            <select name="ado_type">
              ${ADO_TYPES.map((tp) => `<option value="${escapeHTML(tp)}">${escapeHTML(tp)}</option>`).join("")}
            </select>
          </div>
          <div class="field">
            <label>Story Points</label>
            <input class="mono-input" type="number" step="0.5" min="0" name="story_points" placeholder="auto for Story">
          </div>
        </div>
        <div class="form-row">
          <div class="field">
            <label>Swimlane</label>
            <select name="swimlane">
              <option value="">(None)</option>
              ${swimlanes.map((l) => `<option value="${escapeHTML(l)}"${l === defaultLane ? " selected" : ""}>${escapeHTML(l)}</option>`).join("")}
            </select>
          </div>
          <div class="field">
            <label>Recurrence</label>
            <select name="recurrence">
              ${RECURRENCES.map((r) => `<option value="${escapeHTML(r)}">${r || "(None)"}</option>`).join("")}
            </select>
          </div>
        </div>
        <div class="field">
          <label>Parent Task / Story</label>
          <select name="parent_id">
            <option value="">(None)</option>
            ${parents.map((p) => `<option value="${escapeHTML(p.id)}">${escapeHTML(p.id)} — ${escapeHTML(p.title)}</option>`).join("")}
          </select>
        </div>
        <div class="field">
          <label>Tags (comma-separated)</label>
          <input class="mono-input" type="text" name="tags" placeholder="backend, urgent">
        </div>
        <div class="field">
          <label>Markdown Body (optional)</label>
          <textarea name="body" class="md-editor" placeholder="# Description&#10;...&#10;&#10;# Acceptance Criteria&#10;- ..."></textarea>
        </div>
        <div class="modal-actions">
          <button type="button" class="cmd-btn" id="modal-cancel">Cancel</button>
          <button type="submit" class="cmd-btn cmd-primary">Create Task</button>
        </div>
      </form>`
    );

    document.getElementById("modal-cancel").addEventListener("click", closeModal);
    document.getElementById("form-create-task").addEventListener("submit", async (e) => {
      e.preventDefault();
      const fd = new FormData(e.target);
      const title = String(fd.get("title") || "").trim();
      if (!title) {
        document.getElementById("modal-error").innerHTML = `<div class="editor-error-banner">Title is required.</div>`;
        return;
      }
      const tags = String(fd.get("tags") || "")
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);
      const payload = {
        title,
        status: fd.get("status"),
        ado_type: fd.get("ado_type"),
        swimlane: fd.get("swimlane"),
        recurrence: fd.get("recurrence"),
        parent_id: fd.get("parent_id"),
        tags,
        body: fd.get("body"),
      };
      const rawPts = String(fd.get("story_points") || "").trim();
      if (rawPts !== "") {
        const parsed = Number(rawPts);
        if (Number.isNaN(parsed) || parsed < 0) {
          document.getElementById("modal-error").innerHTML = `<div class="editor-error-banner">Story points must be a non-negative number.</div>`;
          return;
        }
        payload.story_points = parsed;
      }

      try {
        const created = await api("/api/tasks", {
          method: "POST",
          body: JSON.stringify(payload),
        });
        closeModal();
        await loadBoard(false);
        await openEditor(created.id, "edit");
        handleAutoSyncFeedback(`Created task ${created.id}`, created);
      } catch (err) {
        document.getElementById("modal-error").innerHTML = `<div class="editor-error-banner">${escapeHTML(err.message)}</div>`;
      }
    });
  }

  async function runSyncAction(endpoint, title) {
    const logs = [];
    openModal(
      title,
      `<p class="sidecar-note">Running ${escapeHTML(title)}...</p>
       <div class="sync-log-box" id="sync-live-log"></div>
       <div class="modal-actions"><button type="button" class="cmd-btn" id="sync-ok" disabled>Running...</button></div>`
    );
    const logBox = document.getElementById("sync-live-log");
    const appendLog = (msg) => {
      if (!msg) return;
      logs.push(msg);
      if (logBox) {
        logBox.textContent = logs.join("\n");
        logBox.scrollTop = logBox.scrollHeight;
      }
    };
    try {
      const res = await apiStream(`${endpoint}/stream`, appendLog);
      await loadBoard(true);
      const conflicts = res.conflicts || [];
      if (conflicts.length > 0) {
        showConflictModal(conflicts, logs);
        return;
      }
      openModal(
        `${title} Complete`,
        `<div class="sync-log-box">${escapeHTML(logs.join("\n") || "Sync completed successfully.")}</div>
         <div class="modal-actions"><button type="button" class="cmd-btn cmd-primary" id="sync-ok">Done</button></div>`
      );
      document.getElementById("sync-ok").addEventListener("click", closeModal);
      showToast(`${title} succeeded`);
    } catch (err) {
      openModal(
        `${title} Failed`,
        `<div class="editor-error-banner">${escapeHTML(err.message)}</div>
         <div class="modal-actions"><button type="button" class="cmd-btn" id="sync-ok">Close</button></div>`
      );
      document.getElementById("sync-ok").addEventListener("click", closeModal);
    }
  }

  function showConflictModal(conflicts, logs) {
    const c = conflicts[0];
    openModal(
      `ADO Sync Conflict (${conflicts.length} remaining)`,
      `<p><strong>${escapeHTML(c.title)}</strong> (<span class="id-chip">${escapeHTML(c.id)}</span>, ADO-${c.ado_id}, remote rev ${c.ado_rev}) was modified remotely.</p>
       <div class="sync-log-box">${escapeHTML(logs.join("\n"))}</div>
       <div class="modal-actions">
         <button type="button" class="cmd-btn" id="conf-abort">Abort</button>
         <button type="button" class="cmd-btn cmd-cyan" id="conf-keep">Keep Local</button>
         <button type="button" class="cmd-btn cmd-danger" id="conf-overwrite">Overwrite Local</button>
       </div>`
    );
    const resolve = async (action) => {
      try {
        await api("/api/sync/resolve", {
          method: "POST",
          body: JSON.stringify({ action, remote: c }),
        });
        await loadBoard(true);
        const rest = conflicts.slice(1);
        if (rest.length > 0) {
          showConflictModal(rest, logs);
        } else {
          closeModal();
          showToast("Conflicts resolved");
        }
      } catch (err) {
        showToast(err.message, true);
      }
    };
    document.getElementById("conf-abort").addEventListener("click", closeModal);
    document.getElementById("conf-keep").addEventListener("click", () => resolve("keep_local"));
    document.getElementById("conf-overwrite").addEventListener("click", () => resolve("overwrite"));
  }

  // --- Navigation & Events ---

  function switchView(nextView) {
    if (!["board", "grid", "reports"].includes(nextView)) return;
    state.view = nextView;
    window.history.replaceState(null, "", `#${nextView}`);
    syncFilterDropdowns();
    renderAll();
    if (nextView === "reports") {
      loadStandup();
    }
  }

  document.addEventListener("click", (e) => {
    if (e.target.closest("select.card-move-select")) return;

    const quickLog = e.target.closest("[data-quick-log]");
    if (quickLog) {
      e.stopPropagation();
      openEditor(quickLog.getAttribute("data-quick-log"), "logs");
      return;
    }

    const archiveGridBtn = e.target.closest("[data-open-archive-grid]");
    if (archiveGridBtn) {
      state.filters.scope = "archive";
      switchView("grid");
      return;
    }

    const viewBtn = e.target.closest("[data-view]");
    if (viewBtn) {
      switchView(viewBtn.getAttribute("data-view"));
      return;
    }

    const scopeBtn = e.target.closest("[data-scope]");
    if (scopeBtn) {
      state.filters.scope = scopeBtn.getAttribute("data-scope");
      state.filters.swimlane = "all";
      renderAll();
      return;
    }

    const laneBtn = e.target.closest("[data-lane-scope]");
    if (laneBtn) {
      const lane = laneBtn.getAttribute("data-lane-scope");
      state.filters.swimlane = state.filters.swimlane === lane ? "all" : lane;
      renderAll();
      return;
    }

    const sortTh = e.target.closest(".data-grid thead th[data-sort]");
    if (sortTh) {
      const k = sortTh.getAttribute("data-sort");
      if (state.sort.key === k) {
        state.sort.dir = state.sort.dir === "asc" ? "desc" : "asc";
      } else {
        state.sort.key = k;
        state.sort.dir = k === "id" || k === "updated_at" ? "desc" : "asc";
      }
      renderDataGrid();
      return;
    }

    const tabBtn = e.target.closest("[data-editor-tab]");
    if (tabBtn) {
      const nextTab = tabBtn.getAttribute("data-editor-tab");
      if (nextTab !== state.editorTab && state.selectedID) {
        guardUnsavedChanges(() => {
          state.editorTab = nextTab;
          state.editorError = "";
          renderEditorContent();
        });
      }
      return;
    }

    const openEl = e.target.closest("[data-open-task]");
    if (openEl) {
      openEditor(openEl.getAttribute("data-open-task"), "edit");
    }
  });

  document.addEventListener("change", async (e) => {
    const moveSel = e.target.closest("select[data-move-task]");
    if (moveSel) {
      e.stopPropagation();
      await moveTaskToStatus(moveSel.getAttribute("data-move-task"), moveSel.value);
    }
  });

  document.getElementById("search-input").addEventListener("input", (e) => {
    state.filters.search = e.target.value;
    renderAll();
  });
  document.getElementById("filter-type").addEventListener("change", (e) => {
    state.filters.adoType = e.target.value;
    renderAll();
  });
  document.getElementById("filter-status").addEventListener("change", (e) => {
    state.filters.status = e.target.value;
    renderAll();
  });
  document.getElementById("filter-swimlane").addEventListener("change", (e) => {
    state.filters.swimlane = e.target.value;
    renderAll();
  });

  document.getElementById("btn-clear-filters").addEventListener("click", () => {
    state.filters = {
      search: "",
      scope: "active",
      adoType: "all",
      status: "all",
      swimlane: "all",
    };
    renderAll();
  });

  document.getElementById("btn-new-task").addEventListener("click", () => guardUnsavedChanges(openCreateTaskModal));
  document.getElementById("btn-refresh").addEventListener("click", () => loadBoard(true));
  document.getElementById("btn-sync-fetch").addEventListener("click", () => runSyncAction("/api/sync/fetch", "ADO Fetch"));
  document.getElementById("btn-sync-push").addEventListener("click", () => runSyncAction("/api/sync/push", "ADO & 7pace Push"));
  document.getElementById("btn-reconcile").addEventListener("click", async () => {
    try {
      await api("/api/recurring/reconcile", { method: "POST" });
      showToast("Recurring templates reconciled");
      await loadBoard(true);
    } catch (err) {
      showToast(err.message, true);
    }
  });

  document.getElementById("modal-close").addEventListener("click", closeModal);
  document.getElementById("modal-backdrop").addEventListener("click", (e) => {
    if (e.target.id === "modal-backdrop") closeModal();
  });
  document.getElementById("editor-modal").addEventListener("click", (e) => {
    if (e.target.id === "editor-modal") closeEditor();
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      if (!document.getElementById("modal-backdrop").classList.contains("hidden")) {
        closeModal();
      } else if (state.editorOpen) {
        closeEditor();
      }
    }
  });

  window.addEventListener("hashchange", () => {
    const v = initialViewFromHash();
    if (v !== state.view) switchView(v);
  });

  loadBoard(false);
})();
