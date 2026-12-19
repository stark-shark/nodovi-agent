"use strict";
// The token comes in the URL fragment from `nodovi open`; keep it for this tab only.
(function () {
  const frag = location.hash.slice(1);
  if (frag) {
    try { sessionStorage.setItem("nodovi-panel", frag); } catch (_) {}
    history.replaceState(null, "", location.pathname);
  }
})();
let token = "";
try { token = sessionStorage.getItem("nodovi-panel") || ""; } catch (_) {}

const $ = (s) => document.querySelector(s);
const el = (tag, props = {}, ...kids) => {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v);
  }
  for (const k of kids) e.append(k);
  return e;
};
const size = (n) => (n >= 1 << 30 ? (n / (1 << 30)).toFixed(1) + " GB" : Math.round(n / (1 << 20)) + " MB");

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: { authorization: "Bearer " + token, ...(body ? { "content-type": "application/json" } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

function showError(msg) {
  const b = $("#err");
  b.textContent = msg || "";
  b.hidden = !msg;
}

let last = null;
let settingsLoaded = false;

function render(st) {
  last = st;
  $("#conn").textContent = "Agent " + st.version;
  $("#conn").className = "pill ok";
  $("#disk").textContent = st.free_bytes ? size(st.free_bytes) + " free on this disk" : "";

  const models = $("#models");
  models.replaceChildren();
  if (!st.files.length) models.append(el("li", { class: "muted" }, "No models yet. Download one below."));
  for (const f of st.files) {
    const id = f.replace(/\.gguf$/i, "");
    models.append(
      el("li", { class: "item" },
        el("div", { class: "grow" }, el("div", { class: "name" }, id)),
        el("button", { class: "btn small danger", onclick: () => del(id) }, "Delete"),
      ),
    );
  }

  const dl = $("#downloads");
  dl.replaceChildren();
  for (const d of st.downloads || []) {
    if (d.state === "done") continue;
    const pct = d.total ? Math.min(100, (100 * d.bytes) / d.total) : 0;
    const label = d.state === "error" ? "Failed: " + d.error
      : d.state === "verifying" ? "Checking the file…"
      : d.state === "queued" ? "Waiting…"
      : `${size(d.bytes)} of ${size(d.total)} · ${pct.toFixed(0)}%`;
    const bar = el("div", { class: "bar" }, el("i"));
    bar.firstChild.style.width = pct + "%";
    dl.append(el("li", { class: "item" }, el("div", { class: "grow" }, el("div", { class: "name" }, d.repo + " / " + d.file), el("div", { class: "sub" }, label), d.state === "error" ? "" : bar)));
  }

  if (!settingsLoaded) {
    const f = $("#settings");
    for (const [k, v] of Object.entries(st.llama || {})) if (f.elements[k]) f.elements[k].value = v;
    settingsLoaded = true;
  }
  $("#settings-note").textContent = st.managed
    ? "Saving restarts llama.cpp with the new settings. Leave a field empty for llama.cpp's default."
    : "You run your own model server, so these settings only apply when the agent runs llama.cpp for you.";

  $("#remote").textContent = st.remote
    ? "On. People who manage this machine in your Nodovi dashboard can download, switch and delete models and change these settings. Nothing from the dashboard can run other programs here. To turn it off, set \"remote_management\": \"off\" in your policy file."
    : "Off. Only you, on this computer, can change models and settings. To turn it on, remove \"remote_management\": \"off\" from your policy file.";
  if (st.state === "error" && st.error) showError("Last change from the dashboard wasn't applied: " + st.error);
  const dep = $("#deprovisioned");
  dep.hidden = !st.deprovisioned;
  if (st.deprovisioned) {
    dep.textContent = "Disconnected by Nodovi: " + st.deprovisioned.message;
    $("#conn").textContent = "Disconnected";
    $("#conn").className = "pill bad";
  }
}

async function refresh() {
  if (!token) {
    $("#conn").textContent = "No token";
    $("#conn").className = "pill bad";
    showError("Open this panel with `nodovi open` in a terminal on this computer.");
    return;
  }
  try {
    render(await api("GET", "/api/status"));
    if (!$("#err").textContent.startsWith("Last change")) showError("");
  } catch (e) {
    $("#conn").textContent = "Not connected";
    $("#conn").className = "pill bad";
    showError(e.message);
  }
}

async function del(id) {
  if (!confirm(`Delete ${id} from this machine? Downloaded files are removed; a model you added with "nodovi models add" keeps your original file.`)) return;
  try { await api("DELETE", "/api/models/" + encodeURIComponent(id)); refresh(); } catch (e) { showError(e.message); }
}

async function pull(repo, file, revision) {
  try { await api("POST", "/api/pull", { repo, file, ...(revision ? { revision } : {}) }); refresh(); } catch (e) { showError(e.message); }
}

for (const sel of document.querySelectorAll(".ctype")) {
  for (const t of ["f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"]) sel.append(el("option", {}, t));
}

$("#settings").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const f = ev.target;
  const body = {};
  for (const name of ["ctx_size", "gpu_layers", "parallel", "threads", "batch_size", "models_max"]) {
    const v = f.elements[name].value.trim();
    if (v !== "") body[name] = Number(v);
  }
  for (const name of ["flash_attn", "cache_type_k", "cache_type_v"]) if (f.elements[name].value) body[name] = f.elements[name].value;
  try {
    await api("PUT", "/api/settings", body);
    $("#saved").textContent = "Saved. llama.cpp is restarting.";
    setTimeout(() => ($("#saved").textContent = ""), 4000);
    showError("");
  } catch (e) { showError(e.message); }
});

$("#manual").addEventListener("submit", (ev) => {
  ev.preventDefault();
  const f = ev.target.elements;
  pull(f.repo.value.trim(), f.file.value.trim(), f.revision.value.trim());
  ev.target.reset();
});

$("#search").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const q = $("#q").value.trim();
  const out = $("#results");
  if (!q) return;
  out.replaceChildren(el("li", { class: "muted" }, "Searching…"));
  try {
    const res = await fetch("https://huggingface.co/api/models?filter=gguf&sort=downloads&limit=12&search=" + encodeURIComponent(q));
    const repos = await res.json();
    out.replaceChildren();
    if (!repos.length) out.append(el("li", { class: "muted" }, "No GGUF models found."));
    for (const r of repos) {
      const files = el("ul", { class: "files" });
      const item = el("li", { class: "item" },
        el("div", { class: "grow" }, el("div", { class: "name" }, r.id), el("div", { class: "sub" }, (r.downloads || 0).toLocaleString() + " downloads"), files),
      );
      const btn = el("button", { class: "btn small", onclick: () => listFiles(r.id, files, btn) }, "Show files");
      item.append(btn);
      out.append(item);
    }
  } catch (_) {
    out.replaceChildren(el("li", { class: "muted" }, "Couldn't reach Hugging Face from this browser. Enter the repository and file by hand instead."));
  }
});

async function listFiles(repo, ul, btn) {
  btn.disabled = true;
  ul.replaceChildren(el("li", { class: "muted" }, "Loading files…"));
  try {
    const res = await fetch(`https://huggingface.co/api/models/${repo}/tree/main?recursive=1`);
    const files = (await res.json()).filter((f) => f.type === "file" && /\.gguf$/i.test(f.path) && !/mmproj/i.test(f.path) && !/-0000[2-9]-of-|-000[1-9]\d-of-/.test(f.path));
    ul.replaceChildren();
    for (const f of files) {
      const sz = f.lfs ? f.lfs.size : f.size;
      ul.append(el("li", { class: "item" }, el("div", { class: "grow" }, el("div", { class: "name" }, f.path), el("div", { class: "sub" }, size(sz))), el("button", { class: "btn small primary", onclick: () => pull(repo, f.path) }, "Download")));
    }
    if (!files.length) ul.append(el("li", { class: "muted" }, "No .gguf files in this repository."));
    btn.remove();
  } catch (_) {
    ul.replaceChildren(el("li", { class: "muted" }, "Couldn't list files."));
    btn.disabled = false;
  }
}

refresh();
setInterval(refresh, 2000);
