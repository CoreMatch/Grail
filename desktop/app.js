const form = document.querySelector("#publish");
const fields = document.querySelector("#fields");
const select = document.querySelector("#select");
const submit = document.querySelector("#submit");
const status = document.querySelector("#status");
const list = document.querySelector("#artifacts");
const empty = document.querySelector("#empty");
const rowTemplate = document.querySelector("#artifact-row");
const preferencesStatus = document.querySelector("#preferences-status");
const preferenceFields = ["baseURL", "project", "channel", "defaultPlatform", "builder"];
let pendingSave = Promise.resolve();

function showPreferencesStatus(message) {
  preferencesStatus.textContent = message;
  preferencesStatus.hidden = !message;
}

async function loadPreferences() {
  try {
    const prefs = await window.go.main.DesktopApp.LoadPreferences();
    for (const name of preferenceFields) {
      if (prefs[name]) form.elements.namedItem(name).value = prefs[name];
    }
  } catch (error) {
    showPreferencesStatus(`读取发布设置失败：${error}`);
  } finally {
    fields.disabled = false;
  }
}

form.addEventListener("change", (event) => {
  if (!preferenceFields.includes(event.target.name)) return;
  const prefs = Object.fromEntries(preferenceFields.map((name) => [
    name, form.elements.namedItem(name).value.trim(),
  ]));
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

function updateArtifacts() {
  empty.hidden = list.children.length > 0;
  submit.disabled = list.children.length === 0;
}

select.addEventListener("click", async () => {
  select.disabled = true;
  try {
    const files = await window.go.main.DesktopApp.SelectArtifacts();
    for (const file of files) {
      const row = rowTemplate.content.firstElementChild.cloneNode(true);
      row.dataset.path = file.path;
      row.querySelector(".file").textContent = file.path;
      row.querySelector('[name="name"]').value = file.name;
      row.querySelector('[name="platform"]').value = form.elements.defaultPlatform.value.trim() || "linux-amd64";
      row.querySelector(".remove").addEventListener("click", () => {
        row.remove();
        updateArtifacts();
      });
      list.append(row);
    }
    if (files.length > 0) showStatus("");
  } catch (error) {
    showStatus(String(error), "error");
  } finally {
    select.disabled = false;
    updateArtifacts();
  }
});

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (fields.disabled || list.children.length === 0) return;

  const data = new FormData(form);
  const value = (name) => data.get(name).trim();
  const input = {
    baseURL: value("baseURL"),
    project: value("project"),
    channel: value("channel"),
    version: value("version"),
    builder: value("builder"),
    commit: value("commit"),
    force: data.has("force"),
    derivedChannel: value("derivedChannel"),
    derivedVersion: value("derivedVersion"),
    derivedNote: value("derivedNote"),
    sameContent: data.has("sameContent"),
    resources: Array.from(list.children, (row) => ({
      name: row.querySelector('[name="name"]').value.trim(),
      platform: row.querySelector('[name="platform"]').value.trim(),
      path: row.dataset.path,
    })),
  };

  fields.disabled = true;
  submit.disabled = true;
  submit.textContent = "发布中…";
  showStatus("正在提交给 Cupbearer…");
  try {
    const result = await window.go.main.DesktopApp.Publish(input, value("publishToken"), value("readToken"));
    showStatus(result, "success");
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
