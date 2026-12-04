"use strict";

// Pure safe DOM renderer: uses only createElement, textContent, classList,
// setAttribute, addEventListener, and replaceChildren.

const state = {
  snapshot: null,
  filter: "all",
  search: "",
  selectedTaskName: null,
};

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== undefined && text !== null) {
    node.textContent = String(text);
  }
  return node;
}

function formatShortTime(iso) {
  if (!iso) {
    return "--";
  }
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) {
    return iso;
  }
  return d.toLocaleTimeString([], { hour12: false });
}

function shortLabel(name) {
  if (name === "platform-agent") {
    return "PLAT";
  }
  if (name.startsWith("session-")) {
    return "SES";
  }
  if (name.startsWith("cluster-agent-")) {
    return name.slice("cluster-agent-".length);
  }
  return name.slice(0, 6);
}

function stateClass(taskState) {
  switch (taskState) {
    case "Running":
      return "state-running";
    case "Starting":
      return "state-starting";
    case "Suspending":
      return "state-suspending";
    case "Failed":
      return "state-failed";
    case "Drifted":
      return "state-drifted";
    default:
      return "state-suspended";
  }
}

function matchesFilter(task) {
  if (state.search) {
    const q = state.search.toLowerCase();
    if (!task.name.toLowerCase().includes(q) && !(task.workerPod || "").toLowerCase().includes(q)) {
      return false;
    }
  }
  switch (state.filter) {
    case "Running":
      return task.state === "Running";
    case "Suspended":
      return task.state === "Suspended";
    case "Transitioning":
      return task.state === "Starting" || task.state === "Suspending";
    case "Attention":
      return task.state === "Drifted" || task.state === "Failed" || Boolean(task.drifted);
    default:
      return true;
  }
}

function renderSnapshot(snap) {
  state.snapshot = snap;

  const connDot = document.getElementById("conn-dot");
  connDot.classList.add("live");

  const modeBadge = document.getElementById("mode-badge");
  modeBadge.className = "badge badge-mode " + (snap.mode === "mock" ? "mock" : "live");
  modeBadge.textContent = (snap.mode === "mock" ? "MOCK REPLAY" : "LIVE") + " · " + (snap.cluster || "");

  const driftBadge = document.getElementById("drift-badge");
  if (snap.drift && snap.drift.drifted) {
    driftBadge.className = "badge badge-drift drifted";
    driftBadge.textContent = "AXGatewayDrifted";
  } else {
    driftBadge.className = "badge badge-drift";
    driftBadge.textContent = "GATEWAY SYNCED";
  }

  document.getElementById("last-updated").textContent = "Updated " + formatShortTime(snap.generatedAt);

  // KPI 1: Registered AX Fleet
  document.getElementById("kpi-atespace").textContent = "atespace: " + (snap.atespace || "default");
  document.getElementById("kpi-total").textContent = String(snap.fleet.total);
  document.getElementById("kpi-running").textContent = String(snap.fleet.running);
  document.getElementById("kpi-suspended").textContent = String(snap.fleet.suspended);
  document.getElementById("kpi-drifted").textContent = String(snap.fleet.drifted);
  const driftedPill = document.getElementById("kpi-drifted").parentElement;
  if (snap.fleet.drifted > 0) {
    driftedPill.classList.add("alert");
  } else {
    driftedPill.classList.remove("alert");
  }

  // KPI 2: Shared gVisor Workers
  const wp = snap.workerPool;
  document.getElementById("kpi-pool-name").textContent = "WorkerPool/" + (wp.poolName || "gvisor-pool");
  document.getElementById("kpi-workers-ready").textContent = wp.readyWorkers + "/" + wp.totalWorkers;
  document.getElementById("kpi-active-actors").textContent = wp.activeActors + " live Actors packed";
  document.getElementById("kpi-consolidation-pct").textContent = wp.consolidationPercent.toFixed(1) + "%";
  document.getElementById("kpi-consolidation-bar").style.width = Math.min(100, Math.max(0, wp.consolidationPercent)) + "%";
  const equivGiB = Math.round((wp.equivalentAlwaysOnMemoryMiB || 0) / 1024);
  document.getElementById("kpi-node-usage").textContent =
    "Workers: " + wp.workersCpuMillicores + "m / " + wp.workersMemoryMiB + "MiB · Node: " +
    wp.nodeCpuPercent + "% CPU, " + wp.nodeMemoryPercent + "% RAM (vs " + equivGiB + "GiB always-on)";

  // KPI 3: Zero-Secret Boundary
  const sec = snap.security;
  document.getElementById("kpi-gateway-name").textContent = sec.gatewayName || "kube-agents-agent-gw";
  document.getElementById("kpi-sandbox-secrets").textContent = String(sec.sandboxCredentialsCount);
  document.getElementById("kpi-policy-parity").textContent = sec.policyFixturePassed + "/" + sec.policyFixtureTotal;
  document.getElementById("kpi-oidc-pct").textContent = sec.oidcActorJwtPercent + "%";

  renderFleetGrid(snap.tasks || []);
  renderWorkers(wp.workers || []);
  renderProxyFeed(snap.proxyEvents || [], sec);
}

function renderFleetGrid(tasks) {
  const grid = document.getElementById("fleet-grid");
  const frag = document.createDocumentFragment();

  for (const task of tasks) {
    if (!matchesFilter(task)) {
      continue;
    }
    const classes = ["agent-tile", stateClass(task.state)];
    if (task.mode === "shared" || task.mode === "session") {
      classes.push("special");
    }
    if (state.selectedTaskName === task.name) {
      classes.push("selected");
    }
    const btn = el("button", classes.join(" "), shortLabel(task.name));
    btn.type = "button";
    btn.setAttribute("role", "listitem");
    btn.setAttribute("title", task.name + " (" + task.state + ")");
    btn.setAttribute("aria-label", task.name + " status " + task.state);
    btn.addEventListener("click", () => openTaskDrawer(task));
    frag.appendChild(btn);
  }

  grid.replaceChildren(frag);
}

function renderWorkers(workers) {
  const container = document.getElementById("workers-grid");
  const frag = document.createDocumentFragment();

  for (const w of workers) {
    const hasActive = Array.isArray(w.activeActors) && w.activeActors.length > 0;
    const card = el("div", "worker-card" + (hasActive ? " active" : ""));

    const head = el("div", "worker-head");
    head.appendChild(el("span", "worker-name", w.name));
    head.appendChild(el("span", "worker-status", w.ready ? "READY" : w.phase || "PENDING"));
    card.appendChild(head);

    card.appendChild(el("div", "worker-stats", "CPU " + w.cpuMillicores + "m · RAM " + w.memoryMiB + "MiB"));

    const list = el("div", "actor-list");
    if (hasActive) {
      for (const actor of w.activeActors) {
        const chip = el("button", "actor-chip");
        chip.type = "button";
        chip.appendChild(el("span", "", actor.taskName));
        chip.appendChild(el("span", "", actor.mode));
        chip.addEventListener("click", () => {
          const found = (state.snapshot && state.snapshot.tasks || []).find((t) => t.name === actor.taskName);
          openTaskDrawer(found || { name: actor.taskName, state: actor.state, actorUid: actor.actorUid, workerPod: w.name, mode: actor.mode });
        });
        list.appendChild(chip);
      }
    } else {
      list.appendChild(el("div", "actor-idle", "Idle · 0 active Actors"));
    }
    card.appendChild(list);
    frag.appendChild(card);
  }

  container.replaceChildren(frag);
}

function renderProxyFeed(events, sec) {
  document.getElementById("proxy-allow-count").textContent = (sec.allowedCount || 0) + " allowed";
  document.getElementById("proxy-refuse-count").textContent = (sec.refusedCount || 0) + " refused";
  document.getElementById("proxy-redact-count").textContent = (sec.redactedCount || 0) + " redacted";

  const feed = document.getElementById("proxy-feed");
  const frag = document.createDocumentFragment();

  if (events.length === 0) {
    frag.appendChild(el("div", "actor-idle", "No recent proxy events recorded."));
    feed.replaceChildren(frag);
    return;
  }

  for (const ev of events) {
    const row = el("div", "proxy-row");
    row.appendChild(el("span", "proxy-time", formatShortTime(ev.timestamp)));

    const decClass =
      ev.decision === "REFUSED"
        ? "decision-refused"
        : ev.decision === "REDACTED"
          ? "decision-redacted"
          : "decision-allowed";
    const badgeLabel = ev.statusCode ? ev.statusCode + " " + ev.decision : ev.decision;
    row.appendChild(el("span", "decision-badge " + decClass, badgeLabel));

    const detail = el("div", "proxy-detail");
    detail.appendChild(el("span", "proxy-path", (ev.method ? ev.method + " " : "") + (ev.resource || "/")));
    const metaParts = [ev.source, ev.actor || "unknown-actor"];
    if (ev.reason) {
      metaParts.push(ev.reason);
    }
    detail.appendChild(el("span", "proxy-meta", metaParts.join(" · ")));
    row.appendChild(detail);

    frag.appendChild(row);
  }

  feed.replaceChildren(frag);
}

function renderDrawerFields(detail) {
  const body = document.getElementById("drawer-body");
  const frag = document.createDocumentFragment();

  const rows = [
    ["Task ID", detail.name],
    ["State", detail.state],
    ["Mode", detail.mode || "ephemeral"],
    ["Actor UID", detail.actorUid || "--"],
    ["Assigned Worker Pod", detail.workerPod || "None (suspended to GCS)"],
    ["AX Gateway", detail.gateway || "kube-agents-agent-gw"],
    ["Gateway Hash", detail.gatewayHash || "synced"],
    ["Age", detail.age || "--"],
    ["Last Wake", detail.lastWakeAt || "--"],
    ["Last Suspend", detail.lastSuspendAt || "--"],
    ["Resources", detail.resources || "cpu=500m memory=1Gi"],
  ];

  for (const [label, value] of rows) {
    const row = el("div", "detail-row");
    row.appendChild(el("span", "detail-key", label));
    row.appendChild(el("span", "detail-val", value));
    frag.appendChild(row);
  }

  if (Array.isArray(detail.conditions) && detail.conditions.length > 0) {
    const condRow = el("div", "detail-row");
    condRow.appendChild(el("span", "detail-key", "Conditions"));
    for (const c of detail.conditions) {
      condRow.appendChild(el("span", "detail-val", c.type + "=" + c.status + " (" + c.reason + "): " + c.message));
    }
    frag.appendChild(condRow);
  }

  body.replaceChildren(frag);
}

function openTaskDrawer(task) {
  state.selectedTaskName = task.name;
  document.getElementById("drawer-mode").textContent = (task.mode || "ephemeral").toUpperCase();
  document.getElementById("drawer-title").textContent = task.name;
  renderDrawerFields(task);

  const drawer = document.getElementById("detail-drawer");
  drawer.classList.add("open");
  drawer.setAttribute("aria-hidden", "false");

  if (state.snapshot) {
    renderFleetGrid(state.snapshot.tasks || []);
  }

  fetch("/api/task?name=" + encodeURIComponent(task.name))
    .then((resp) => (resp.ok ? resp.json() : null))
    .then((detail) => {
      if (detail && state.selectedTaskName === task.name) {
        renderDrawerFields(detail);
      }
    })
    .catch(() => {
      // Keep cached task metadata already rendered in drawer.
    });
}

function closeTaskDrawer() {
  state.selectedTaskName = null;
  const drawer = document.getElementById("detail-drawer");
  drawer.classList.remove("open");
  drawer.setAttribute("aria-hidden", "true");
  if (state.snapshot) {
    renderFleetGrid(state.snapshot.tasks || []);
  }
}

function fetchSnapshotOnce() {
  fetch("/api/snapshot")
    .then((resp) => (resp.ok ? resp.json() : null))
    .then((snap) => {
      if (snap) {
        renderSnapshot(snap);
      }
    })
    .catch(() => {
      document.getElementById("conn-dot").classList.remove("live");
    });
}

function connectSSE() {
  if (typeof EventSource === "undefined") {
    setInterval(fetchSnapshotOnce, 2000);
    return;
  }
  const source = new EventSource("/api/events");
  source.addEventListener("snapshot", (ev) => {
    try {
      const snap = JSON.parse(ev.data);
      renderSnapshot(snap);
    } catch (_) {
      // Ignore malformed frame.
    }
  });
  source.addEventListener("error", () => {
    document.getElementById("conn-dot").classList.remove("live");
  });
}

function wireControls() {
  const filterGroup = document.getElementById("filter-group");
  filterGroup.addEventListener("click", (ev) => {
    const btn = ev.target.closest(".filter-btn");
    if (!btn) {
      return;
    }
    state.filter = btn.getAttribute("data-filter") || "all";
    for (const node of filterGroup.querySelectorAll(".filter-btn")) {
      node.classList.toggle("active", node === btn);
    }
    if (state.snapshot) {
      renderFleetGrid(state.snapshot.tasks || []);
    }
  });

  document.getElementById("fleet-search").addEventListener("input", (ev) => {
    state.search = ev.target.value.trim();
    if (state.snapshot) {
      renderFleetGrid(state.snapshot.tasks || []);
    }
  });

  document.getElementById("drawer-close").addEventListener("click", closeTaskDrawer);
  document.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      closeTaskDrawer();
    }
  });
}

document.addEventListener("DOMContentLoaded", () => {
  wireControls();
  fetchSnapshotOnce();
  connectSSE();
});
