"use strict";
const $ = (id) => document.getElementById(id);
const key = location.hash.slice(1) || sessionStorage.getItem("session") || "";
if (location.hash) {
  sessionStorage.setItem("session", key);
  history.replaceState(null, "", "/");
}
const el = (tag, text = "", cls = "") => {
  const e = document.createElement(tag);
  e.textContent = text;
  e.className = cls;
  return e;
};
const btn = (label, fn, cls) => {
  const b = el("button", label, cls);
  b.onclick = fn;
  return b;
};
let nodes = [],
  selected = -1,
  tab = "Actors",
  page = 0,
  paused = false,
  loading = false,
  active = null,
  revision = "",
  epoch = 0;
async function request(path, options = {}) {
  const response = await fetch(path, {
    ...options,
    headers: { Authorization: "Bearer " + key, ...options.headers },
  });
  if (!response.ok)
    throw Error(
      response.status === 401
        ? "Open the full session link printed by atomosctl."
        : (await response.text()).trim(),
    );
  return response.json();
}
function render() {
  const scope = nodes
    .map(({ Runtime: n }, i) => ({ n, i }))
    .filter((x) => x.n && (selected === -1 || selected === x.i));
  const list = scope.map((x) => x.n);
  const tally = (fn) => list.reduce((s, n) => s + fn(n), 0);
  const actors = list.flatMap((n) => n.Actors || []);
  const status = (n) => (!n ? "Unavailable" : n.Healthy ? "Healthy" : n.State);
  const choose = (i) => {
    selected = i;
    page = 0;
    render();
  };
  $("nodes").replaceChildren(
    btn(
      "All nodes   ·   " + nodes.length,
      () => choose(-1),
      selected === -1 ? "current" : "",
    ),
  );
  nodes.forEach(({ Runtime: n, Address }, i) => {
    const b = btn("", () => choose(i), selected === i ? "current" : "");
    b.append(
      el("span", "", n?.Healthy ? "dot good" : "dot bad"),
      document.createTextNode(n?.Node || Address),
      el("small", status(n)),
    );
    b.title = Address;
    $("nodes").append(b);
  });
  const missing = new Set(
    list.flatMap((n) =>
      (n.Peers || []).filter(
        (name) =>
          !nodes.some(
            (r) => r.Runtime?.Node === name && r.Runtime?.Cosmos === n.Cosmos,
          ),
      ),
    ),
  );
  $("peers").textContent = missing.size
    ? "Peers without live endpoints: " + [...missing].join(", ")
    : "";
  for (const n of list) {
    if (n.ClusterError) $("peers").append(" · " + n.Node + " · " + n.ClusterError);
  }
  $("heading").textContent =
    selected < 0
      ? "All nodes"
      : nodes[selected]?.Runtime?.Node || "Unavailable";
  $("subtitle").textContent =
    selected < 0
      ? nodes.length +
        " configured · " +
        list.length +
        " reporting · " +
        [...new Set(list.map((n) => n.Cosmos))].join(", ")
      : nodes[selected].Address +
        " · " +
        (list[0]?.Cosmos || nodes[selected].Error);
  $("stats").replaceChildren();
  const metrics = [
    [
      "Healthy nodes",
      list.filter((n) => n.Healthy).length +
        " / " +
        (selected < 0 ? nodes.length : 1),
      Math.round(tally((n) => n.HeapBytes) / 1048576) + " MiB heap",
    ],
    [
      "Actors",
      actors.length,
      actors.filter((a) => a.State === "Busy" || a.State === "Quarantined")
        .length + " busy",
    ],
    [
      "Queued messages",
      actors.reduce((s, a) => s + a.Queue, 0),
      actors.reduce((s, a) => s + a.Pending, 0) + " pending callbacks",
    ],
    [
      "Active waits",
      tally((n) => n.Waits?.length || 0),
      tally((n) => n.Cycles) +
        " cycles · " +
        tally((n) => n.Timeouts) +
        " timeouts",
    ],
  ];
  for (const [title, v, note] of metrics) {
    const box = el("section");
    box.append(
      el("small", title),
      el("strong", list.length ? v : "—"),
      el("small", list.length ? note : "No live data"),
    );
    $("stats").append(box);
  }
  const headers = {
    Nodes: [
      "Node",
      "Cosmos",
      "State",
      "Live / Serve / Place",
      "Reasons",
      "Watch revision / age",
      "Uptime",
      "Goroutines",
      "Heap",
      "Peers",
      "Capacity",
      "Address",
    ],
    Actors: ["Actor", "Node", "Element", "State", "Queue", "Activity", ""],
    Waits: ["Caller", "Target", "Kind", "Method", "Waiting", "Node", "Observed path"],
    Shards: ["Cosmos", "Shard", "Owner", "Fence", "Actors", "Target", "Phase", "Status", ""],
    Directory: ["Cosmos", "Actor", "Element", "Node", "Shard", "Recovery", "Status"],
    Changes: ["Time", "Cosmos", "Shard", "Source", "Target", "Operator", "Phase", "Operation"],
    Events: ["Time", "Node", "Event", "Target", "Method", "Chain"],
  };
  const head = el("tr");
  for (const h of headers[tab]) head.append(el("th", h));
  $("titles").replaceChildren(head);
  const rows = [];
  const matches = (cells) =>
    cells.join(" ").toLowerCase().includes($("search").value.toLowerCase());
  if (tab === "Nodes") {
    nodes.forEach(({ Runtime: n, Address, Error: failure }, i) => {
      if (selected !== -1 && selected !== i) return;
      const seconds = n?.UptimeSec || 0;
      const uptime =
        seconds < 60
          ? seconds + "s"
          : Math.floor(seconds / 3600) +
            "h " +
            (Math.floor(seconds / 60) % 60) +
            "m";
      const ready = n?.Readiness;
      const cells = n
        ? [
            n.Node,
            n.Cosmos,
            n.Healthy ? n.State : "Unhealthy",
            ready ? [ready.Live, ready.Serving, ready.Placement].map(v => v ? "Yes" : "No").join(" / ") : "—",
            ready?.Reasons?.join(", ") || "—",
            ready?.WatchRevision ? ready.WatchRevision + " / " + ready.WatchAgeMS + "ms" : "—",
            uptime,
            n.Goroutines,
            (n.HeapBytes / 1048576).toFixed(1) + " MiB",
            n.Peers?.join(", ") || "—",
            n.Managed ? (n.Actors || []).filter(a => a.Atom).length + " / " + (n.Capacity || "∞") : "—",
            Address,
          ]
        : ["—", "—", failure, "—", "—", "—", "—", "—", "—", "—", "—", Address];
      if (matches(cells)) rows.push({ cells, n, i });
    });
  }
  const seen = new Set();
  for (const { n, i } of scope) {
    if (["Shards", "Directory", "Changes"].includes(tab)) {
      if (!n.Managed || seen.has(n.Cosmos)) continue;
      seen.add(n.Cosmos);
    }
    for (const [index, a] of (n[tab] || []).entries()) {
      const cells =
        tab === "Shards" ? [n.Cosmos, a.Shard, a.Owner || "Unowned", a.Fence || "—", a.Actors, a.Target || "—", a.Phase || "Stable", a.Failure || (a.Owner ? "—" : "Recovery required")]
        : tab === "Directory" ? [n.Cosmos, a.Atom, a.Element, a.Node, a.Shard, a.Recovery, a.State]
        : tab === "Changes" ? [new Date(a.Updated).toLocaleString(), n.Cosmos, a.Shard, a.Source, a.Target, a.Operator, a.Phase, a.ID]
        : tab === "Actors"
          ? [
              a.Atom || "· Element",
              n.Node,
              a.Element,
              a.State,
              a.Queue,
              a.Handling
                ? a.Handling + " · " + a.BusyMS + " ms"
                : "Idle " + Math.floor(a.IdleMS / 1000) + "s",
            ]
          : tab === "Waits"
            ? [a.From, a.To, a.Kind, a.Method, a.ElapsedMS + " ms", n.Node, n.WaitPaths?.[index] || "—"]
            : [
                new Date(a.Time).toLocaleTimeString(),
                n.Node,
                a.Kind,
                a.To,
                a.Method,
                a.Chain || "—",
              ];
      if (matches(cells)) rows.push({ cells, a, n, i });
    }
  }
  if (tab === "Events") rows.sort((x, y) => y.a.Time.localeCompare(x.a.Time));
  const size = 50;
  page = Math.min(page, Math.max(0, Math.ceil(rows.length / size) - 1));
  const start = page * size;
  $("items").replaceChildren();
  for (const { cells, a, n, i } of rows.slice(start, start + size)) {
    const tr = el("tr");
    for (const value of cells) {
      const td = el("td", value);
      td.title = value;
      if (value === "Waiting" || value === "Running") td.className = "good";
      if (
        value === "Unhealthy" ||
        value === "Busy" ||
        value === "Cycle" ||
        value === "Quarantined"
      )
        td.className = "busy";
      tr.append(td);
    }
    if (tab === "Actors") {
      const td = el("td");
      td.append(btn("Inspect", () => inspect(i, n, a)));
      tr.append(td);
    }
    if (tab === "Shards") {
      const td = el("td");
      td.append(btn("Plan", () => openMove(n.Cosmos, a)));
      tr.append(td);
    }
    $("items").append(tr);
  }
  $("empty").textContent = rows.length
    ? ""
    : !list.length
      ? "No responding nodes"
      : $("search").value
        ? "No matching rows"
        : {
            Shards: "No managed shards reported",
            Directory: "No registered actors",
            Changes: "No recorded shard changes",
            Actors: "No live actors",
            Waits: "No active blocking calls",
            Events: "No events recorded",
          }[tab];
  $("count").textContent = rows.length
    ? start +
      1 +
      "–" +
      Math.min(start + size, rows.length) +
      " of " +
      rows.length
    : "0 rows";
  $("prev").disabled = page === 0;
  $("next").disabled = start + size >= rows.length;
}
async function refresh() {
  if (loading) return;
  loading = true;
  try {
    nodes = await request("/nodes");
    render();
    $("notice").hidden = true;
    $("time").textContent = "Updated " + new Date().toLocaleTimeString();
    $("live").textContent = paused ? "Paused" : "Live";
  } catch (e) {
    $("notice").hidden = false;
    $("notice").textContent = e.message;
    $("live").textContent = "Offline";
  } finally {
    loading = false;
  }
}
function inspect(i, n, a) {
  active = {
    path:
      "/actor?" +
      new URLSearchParams({ node: i, element: a.Element, atom: a.Atom }),
    label: n.Node + " / " + a.Element + " / " + (a.Atom || "Element"),
    a,
    n,
  };
  $("scope").textContent = n.Node + " / " + a.Element;
  $("actor").textContent = a.Atom || a.Element;
  $("facts").replaceChildren();
  for (const [field, value] of Object.entries({
    Runtime: n.RuntimeVersion || "Go",
    State: a.State,
    Instance: a.Instance,
    Queue: a.Queue,
    Pending: a.Pending,
    Fence: a.Fence,
    Shard: a.Shard,
    Incarnation: a.Incarnation,
    Handler: a.Handling || "—",
    Busy: a.BusyMS + " ms",
  })) {
    const d = el("div");
    d.append(el("small", field), document.createTextNode(value));
    $("facts").append(d);
  }
  $("detail").showModal();
  loadData();
}
async function loadData() {
  const seq = ++epoch;
  $("data").readOnly = true;
  $("workerInfo").hidden = true;
  $("workerProfile").textContent = "";
  $("data").value = "";
  $("save").disabled = true;
  $("reload").disabled = !active.a.Inspect;
  if (!active.a.Inspect) {
    $("message").textContent = "This actor has no authorized inspection view.";
    return;
  }
  $("message").textContent = "Reading the mailbox…";
  try {
    const v = await request(active.path);
    if (seq !== epoch) return;
    $("workerInfo").hidden = !v.Profile;
    $("workerProfile").textContent = v.Profile ? JSON.stringify(v.Profile, null, 2) : "";
    revision = v.Revision;
    $("data").value = v.Text;
    $("old").textContent = $("data").value;
    $("data").readOnly = !v.Editable;
    $("save").disabled = !v.Editable;
    $("message").textContent = v.Editable
      ? "Edits apply to live state. Reload discards unsaved changes."
      : "Read-only snapshot";
  } catch (e) {
    if (seq === epoch) $("message").textContent = e.message;
  }
}
$("save").onclick = () => {
  try {
    JSON.parse($("data").value);
  } catch (e) {
    $("message").textContent = e.message;
    return;
  }
  $("target").textContent = active.label;
  $("fresh").textContent = $("data").value;
  $("confirm").showModal();
};
$("apply").onclick = async () => {
  const seq = ++epoch;
  $("confirm").close();
  $("save").disabled = true;
  $("reload").disabled = true;
  $("data").readOnly = true;
  $("message").textContent = "Applying…";
  try {
    const v = await request(active.path, {
      method: "PUT",
      headers: {
        "Content-Type": "application/json",
        "If-Match": '"' + revision + '"',
      },
      body: $("fresh").textContent,
    });
    if (seq !== epoch) return;
    $("workerInfo").hidden = !v.Profile;
    $("workerProfile").textContent = v.Profile ? JSON.stringify(v.Profile, null, 2) : "";
    revision = v.Revision;
    $("data").value = v.Text;
    $("old").textContent = $("data").value;
    $("message").textContent = "Change applied. Showing the updated snapshot.";
    $("data").readOnly = !v.Editable;
    $("save").disabled = !v.Editable;
    refresh();
  } catch (e) {
    if (seq === epoch)
      $("message").textContent = e.message + " · Reload before editing again.";
  } finally {
    if (seq === epoch) $("reload").disabled = false;
  }
};
$("back").onclick = () => $("confirm").close();
$("close").onclick = () => $("detail").close();
$("detail").onclose = () => {
  epoch++;
  $("workerInfo").hidden = true;
  $("workerProfile").textContent = "";
  $("data").value = "";
  $("old").textContent = "";
  $("fresh").textContent = "";
};
$("reload").onclick = loadData;
$("search").oninput = () => {
  page = 0;
  render();
};
$("prev").onclick = () => {
  page--;
  render();
};
$("next").onclick = () => {
  page++;
  render();
};
for (const b of document.querySelectorAll("nav button"))
  b.onclick = () => {
    tab = b.dataset.tab;
    page = 0;
    $("search").value = "";
    for (const t of document.querySelectorAll("nav button"))
      t.classList.toggle("selected", t === b);
    render();
  };
$("refresh").onclick = refresh;
$("pause").onclick = () => {
  paused = !paused;
  $("pause").textContent = paused ? "Resume" : "Pause";
  $("live").textContent = paused ? "Paused" : "Live";
  if (!paused) refresh();
};
refresh();
setInterval(() => {
  if (!paused && !document.hidden) refresh();
}, 2000);

// Bind each preview to the selected trusted endpoint and invalidate it on
// every selection change, including while an earlier request is in flight.
function openMove(cosmos, shard) {
  const modal = $("move"), select = $("destination"), approve = $("approveMove");
  let generation = 0;
  $("moveScope").textContent = cosmos + " · " + (shard.Owner || "Unowned");
  $("moveTitle").textContent = "Shard " + shard.Shard + " · " + shard.Actors + " actors";
  select.replaceChildren(new Option("Choose a target…", ""));
  const choices = new Map();
  nodes.forEach(({Runtime: n}, i) => {
    if (!n?.Managed || n.Cosmos !== cosmos) return;
    const cancel = n.Node === shard.Owner;
    if (cancel && !["planned", "quiesced", "checkpointed"].includes(shard.Phase)) return;
    const item = new Option(cancel ? "Cancel move on " + n.Node : n.Node, String(i));
    item.disabled = !cancel && !n.Readiness?.Placement;
    select.add(item);
    choices.set(String(i), {node: i, target: n.Node, action: cancel ? "cancel" : "preview", shard: shard.Shard});
  });
  function reset() {
    generation++;
    $("previewMove").disabled = !select.value;
    $("planActors").replaceChildren();
    $("blockers").replaceChildren();
    $("planSummary").textContent = "Preview the affected actors and any blockers before approval.";
    approve.hidden = true;
    approve.onclick = null;
  }
  reset();
  select.onchange = reset;
  modal.onclose = reset;
  $("dismissMove").onclick = () => modal.close();
  $("previewMove").onclick = async () => {
    reset();
    const turn = generation, choice = choices.get(select.value);
    if (!choice) return;
    const path = "/shard?" + new URLSearchParams(choice);
    $("planSummary").textContent = "Checking ownership and eligibility…";
    try {
      const plan = await request(path);
      if (turn !== generation) return;
      const canApply = nodes[choice.node]?.Runtime?.Administer;
      $("planSummary").textContent = plan.Action + " · " + plan.Source + " → " + plan.Target +
        " · fence " + plan.Fence + (canApply ? "" : " · Preview only");
      for (const actor of plan.Actors || []) {
        $("planActors").append(el("li", actor.Element + " / " + actor.Atom + " · " + actor.Mode));
      }
      for (const reason of plan.Blockers || []) $("blockers").append(el("p", reason, "bad"));
      if (plan.Blockers?.length || !canApply) return;
      approve.textContent = plan.Action === "cancel" ? "Approve cancellation" :
        plan.Action === "recover" ? "Approve recovery" : "Approve move";
      approve.hidden = false;
      approve.onclick = async () => {
        approve.hidden = true;
        $("previewMove").disabled = true;
        try {
          const state = await request(path, {
            method: "POST",
            headers: {"If-Match": JSON.stringify(plan.Revision)}
          });
          if (turn !== generation) return;
          $("planSummary").textContent = "Operation " + state.ID + " · " + state.Phase + ". Follow progress in Shards.";
          await refresh();
        } catch (e) {
          if (turn === generation) $("planSummary").textContent = e.message;
        }
      };
    } catch (e) {
      if (turn === generation) $("planSummary").textContent = e.message;
    }
  };
  modal.showModal();
}
