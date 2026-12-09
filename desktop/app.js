const form = document.querySelector("#publish");
const fields = document.querySelector("#fields");
const select = document.querySelector("#select");
const addPath = document.querySelector("#add-path");
const submit = document.querySelector("#submit");
const status = document.querySelector("#status");
const list = document.querySelector("#artifacts");
const empty = document.querySelector("#empty");
const rowTemplate = document.querySelector("#artifact-row");
const preferencesStatus = document.querySelector("#preferences-status");
const inspect = document.querySelector("#inspect");
const latestList = document.querySelector("#latest");
const latestEmpty = document.querySelector("#latest-empty");
const dedup = document.querySelector("#dedup");
const detect = document.querySelector("#detect");
const copy = document.querySelector("#copy");
const log = document.querySelector("#log");
const historyPanel = document.querySelector("#history-panel");
const historyList = document.querySelector("#history");
const historyTemplate = document.querySelector("#history-row");
const preferenceFields = ["baseURL", "project", "channel", "defaultPlatform", "builder"];
const history = [];
let pendingSave = Promise.resolve();
let latest = null;

const field = (name) => form.elements.namedItem(name);
const value = (name) => field(name).value.trim();

function showPreferencesStatus(message) {
  preferencesStatus.textContent = message;
  preferencesStatus.hidden = !message;
}

async function loadPreferences() {
  try {
    const prefs = await window.go.main.DesktopApp.LoadPreferences();
    for (const name of preferenceFields) {
      if (prefs[name]) field(name).value = prefs[name];
    }
    if (typeof prefs.verify === "boolean") field("verify").checked = prefs.verify;
  } catch (error) {
    showPreferencesStatus(`读取发布设置失败：${error}`);
  } finally {
    fields.disabled = false;
  }
}

form.addEventListener("change", (event) => {
  if (!preferenceFields.includes(event.target.name) && event.target.name !== "verify") return;
  const prefs = Object.fromEntries(preferenceFields.map((name) => [name, value(name)]));
  prefs.verify = field("verify").checked;
  pendingSave = pendingSave.then(async () => {
    try {
      await window.go.main.DesktopApp.SavePreferences(prefs);
      showPreferencesStatus("");
    } catch (error) {
      showPreferencesStatus(`保存发布设置失败：${error}`);
    }
  });
});

function showStatus(message, state = "") {
  status.textContent = message;
  status.dataset.state = state;
}

function formatSize(bytes) {
  if (!bytes) return "";
  const units = ["B", "KiB", "MiB", "GiB"];
  let size = bytes;
  let unit = 0;
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024;
    unit += 1;
  }
  return `（${size.toFixed(unit === 0 ? 0 : 1)} ${units[unit]}）`;
}

function updateArtifacts() {
  empty.hidden = list.children.length > 0;
  submit.disabled = list.children.length === 0;
}

function addRow(artifact, resource = {}) {
  const row = rowTemplate.content.firstElementChild.cloneNode(true);
  row.dataset.path = artifact.path;
  row.querySelector(".path").textContent = artifact.path;
  row.querySelector(".size").textContent = formatSize(artifact.size);
  row.querySelector('[name="name"]').value = resource.name ?? artifact.name;
  row.querySelector('[name="platform"]').value =
    resource.platform ?? (value("defaultPlatform") || "linux-amd64");
  row.querySelector(".remove").addEventListener("click", () => {
    row.remove();
    updateArtifacts();
  });
  list.append(row);
  updateArtifacts();
}

function collectInput() {
  const data = new FormData(form);
  const read = (name) => (data.get(name) ?? "").trim();
  return {
    baseURL: read("baseURL"),
    project: read("project"),
    channel: read("channel"),
    version: read("version"),
    builder: read("builder"),
    commit: read("commit"),
    force: data.has("force"),
    derivedChannel: read("derivedChannel"),
    derivedVersion: read("derivedVersion"),
    derivedNote: read("derivedNote"),
    sameContent: data.has("sameContent"),
    resources: Array.from(list.children, (row) => ({
      name: row.querySelector('[name="name"]').value.trim(),
      platform: row.querySelector('[name="platform"]').value.trim(),
      path: row.dataset.path,
    })),
  };
}

select.addEventListener("click", async () => {
  select.disabled = true;
  try {
    const files = await window.go.main.DesktopApp.SelectArtifacts();
    for (const file of files) addRow(file);
    if (files.length > 0) showStatus("");
  } catch (error) {
    showStatus(String(error), "error");
  } finally {
    select.disabled = false;
  }
});

addPath.addEventListener("click", async () => {
  const path = value("manualPath");
  if (!path) return;
  addPath.disabled = true;
  try {
    addRow(await window.go.main.DesktopApp.AddArtifact(path));
    field("manualPath").value = "";
    showStatus("");
  } catch (error) {
    showStatus(`无法添加 ${path}：${error}`, "error");
  } finally {
    addPath.disabled = false;
  }
});

function renderLatest() {
  latestList.replaceChildren();
  if (!latest) {
    latestList.hidden = true;
    latestEmpty.hidden = false;
    latestEmpty.textContent = "该渠道暂无可选版本，可以直接做首次发布。";
    updateDedupHint();
    return;
  }
  latestEmpty.hidden = true;
  latestList.hidden = false;
  const rows = [
    ["版本", latest.version],
    ["发布序号", String(latest.seq)],
    ["提交", latest.commit || "未记录"],
    ["构建器", latest.builder || "未记录"],
    ["构建时间", latest.builtAt || "未记录"],
    ["资源", latest.resources.map((item) => `${item.name}（${item.platform}）${formatSize(item.size)}`).join("、") || "无"],
  ];
  for (const [term, detail] of rows) {
    const dt = document.createElement("dt");
    dt.textContent = term;
    const dd = document.createElement("dd");
    dd.textContent = detail;
    latestList.append(dt, dd);
  }
  updateDedupHint();
}

function updateDedupHint() {
  const sameCommit = latest && latest.commit && value("commit") === latest.commit && !field("force").checked;
  dedup.hidden = !sameCommit;
  dedup.textContent = sameCommit
    ? `latest ${latest.version} 已由同一提交构建，发布会被跳过；勾选「即使 latest 来自同一提交也发布」可强制发布。`
    : "";
}

inspect.addEventListener("click", async () => {
  inspect.disabled = true;
  try {
    latest = await window.go.main.DesktopApp.InspectLatest(
      value("baseURL"), value("project"), value("channel"), value("readToken"),
    );
    renderLatest();
    showStatus("");
  } catch (error) {
    latest = null;
    latestList.hidden = true;
    latestEmpty.hidden = false;
    latestEmpty.textContent = `查询失败：${error}`;
    updateDedupHint();
  } finally {
    inspect.disabled = false;
  }
});

field("commit").addEventListener("input", updateDedupHint);
field("force").addEventListener("change", updateDedupHint);

detect.addEventListener("click", async () => {
  const first = list.children[0]?.dataset.path;
  if (!first) {
    showStatus("先选择产物，再读取 Git 提交", "error");
    return;
  }
  const dir = first.replace(/[\\/][^\\/]*$/, "") || first;
  detect.disabled = true;
  try {
    field("commit").value = await window.go.main.DesktopApp.DetectCommit(dir);
    updateDedupHint();
    showStatus("");
  } catch (error) {
    showStatus(`读取 Git 提交失败：${error}`, "error");
  } finally {
    detect.disabled = false;
  }
});

copy.addEventListener("click", async () => {
  try {
    const command = await window.go.main.DesktopApp.EquivalentCommand(collectInput());
    await window.runtime.ClipboardSetText(command);
    showStatus("已复制等效 CLI 命令，令牌仍通过环境变量提供", "success");
  } catch (error) {
    showStatus(`复制失败：${error}`, "error");
  }
});

function appendLog(message, state = "") {
  const item = document.createElement("li");
  item.textContent = message;
  item.dataset.state = state;
  log.append(item);
}

if (window.runtime?.EventsOn) {
  window.runtime.EventsOn("grail:progress", (stage) => appendLog(stage));
}

function describeResult(result) {
  if (result.skipped) return { message: result.message, state: "success" };
  if (!result.verify) return { message: result.message, state: "success" };
  if (result.verify.ok) {
    return { message: `${result.message}，已回读并校验 ${result.verify.resources.length} 个资源`, state: "success" };
  }
  return { message: `${result.message}，但校验未通过`, state: "error" };
}

function logVerification(report) {
  if (report.error) {
    appendLog(`回读清单失败：${report.error}`, "error");
    return;
  }
  for (const resource of report.resources) {
    const label = `${resource.name}（${resource.platform}）`;
    appendLog(resource.matched ? `✓ ${label} 摘要与大小一致` : `✗ ${label} ${resource.error}`, resource.matched ? "ok" : "error");
  }
}

function pushHistory(input, result) {
  history.unshift({ input, result, at: new Date() });
  history.length = Math.min(history.length, 10);
  historyList.replaceChildren();
  for (const entry of history) {
    const row = historyTemplate.content.firstElementChild.cloneNode(true);
    const { message, state } = describeResult(entry.result);
    row.querySelector(".entry").textContent =
      `${entry.at.toLocaleTimeString()} · ${entry.input.project}/${entry.input.channel}/${entry.input.version} · ${message}`;
    row.dataset.state = state;
    row.querySelector(".refill").addEventListener("click", () => refill(entry.input));
    historyList.append(row);
  }
  historyPanel.hidden = false;
}

function refill(input) {
  for (const [name, item] of Object.entries(input)) {
    const element = field(name);
    if (!element) continue;
    if (element.type === "checkbox") element.checked = Boolean(item);
    else element.value = item;
  }
  list.replaceChildren();
  for (const resource of input.resources) addRow({ path: resource.path, name: resource.name, size: 0 }, resource);
  showStatus("已回填参数；请确认产物文件未发生变化");
}

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (fields.disabled || list.children.length === 0) return;

  const input = collectInput();
  const verify = field("verify").checked;
  log.replaceChildren();
  fields.disabled = true;
  submit.disabled = true;
  submit.textContent = "发布中…";
  showStatus("正在提交给 Cupbearer…");
  try {
    const result = await window.go.main.DesktopApp.Publish(input, value("publishToken"), value("readToken"), verify);
    if (result.verify) logVerification(result.verify);
    const { message, state } = describeResult(result);
    showStatus(message, state);
    pushHistory(input, result);
  } catch (error) {
    showStatus(String(error), "error");
  } finally {
    fields.disabled = false;
    submit.textContent = "发布版本";
    updateArtifacts();
  }
});

updateArtifacts();
loadPreferences();
