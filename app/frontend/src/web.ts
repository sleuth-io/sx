// Web mode: the same frontend served by `sx-app serve` (docs/app-web.md).
// The server marks index.html with window.__SX_WEB__; installWebBridge then
// provides window.go / window.runtime — the two globals the generated Wails
// bindings call — backed by HTTP instead of the native bridge.

type Listener = { event: string; cb: (...data: unknown[]) => void; left: number };
type DropCallback = (x: number, y: number, paths: string[]) => void;

declare global {
  interface Window {
    __SX_WEB__?: boolean;
  }
}

export const isWeb = window.__SX_WEB__ === true;

const headers = { "X-Sx-Web": "1" };

async function reply(res: Response): Promise<unknown> {
  const body = await res.json().catch(() => ({ error: res.statusText }));
  // Reject with the bare message, as the Wails bridge does.
  if (!res.ok) throw body.error ?? res.statusText;
  return body.result;
}

function call(method: string, args: unknown[]): Promise<unknown> {
  return fetch(`/api/call/${method}`, {
    method: "POST",
    headers: { ...headers, "Content-Type": "application/json" },
    body: JSON.stringify(args),
  }).then(reply);
}

function upload(files: File[]): Promise<unknown> {
  const form = new FormData();
  for (const f of files) {
    // webkitRelativePath keeps a picked folder's structure.
    form.append("file", f, encodeURIComponent(f.webkitRelativePath || f.name));
  }
  return fetch("/api/drafts/upload", { method: "POST", headers, body: form }).then(reply);
}

function pick(folder: boolean): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    input.webkitdirectory = folder;
    input.oncancel = () => reject("cancelled");
    input.onchange = () => upload([...(input.files ?? [])]).then(resolve, reject);
    input.click();
  });
}

function download(path: string, params: Record<string, string>): string {
  const a = document.createElement("a");
  a.href = `${path}?${new URLSearchParams(params)}`;
  a.download = "";
  a.click();
  return ""; // no saved path to report; the browser shows the download
}

function openURL(url: string) {
  // Same rule as the desktop: only http(s), never another scheme.
  if (/^https?:\/\//i.test(url)) window.open(url, "_blank", "noopener");
}

export function installWebBridge() {
  // Files from the last window drop, uploaded when the app asks for the
  // draft (it calls CreateDraftFromPaths with whatever OnFileDrop gave it).
  let dropped: File[] = [];
  let onDrop: ((e: DragEvent) => void) | null = null;

  // Methods the server refuses (they need the local machine) that the app
  // calls unprompted, answered here so nothing errors on load; plus the
  // browser versions of the native pickers and save dialogs.
  const local: Record<string, (...args: never[]) => unknown> = {
    CheckForUpdate: () => ({}),
    InstalledAssets: () => [],
    ListAIClients: () => [],
    ListSyncFolders: () => [],
    ListGitRepos: () => [],
    GitHubAccount: () => "",
    GitStatus: () => ({ available: false, reason: "" }),
    Quit: () => undefined,
    HideApp: () => undefined,
    PickFilesForDraft: () => pick(false),
    PickFolderForDraft: () => pick(true),
    CreateDraftFromPaths: () => upload(dropped),
    DownloadAsset: (name: string) => download("/api/download/asset", { name }),
    ExportCollectionBundle: (name: string, format: string) =>
      download("/api/download/collection", { name, format }),
    StartSleuthLogin: async (serverURL: string) => {
      const start = (await call("StartSleuthLogin", [serverURL])) as {
        verificationUri: string;
        userCode: string;
      };
      // A popup blocker may eat this; browserOpened stays false so the
      // app also shows the address and code to enter by hand.
      openURL(`${start.verificationUri}?user_code=${encodeURIComponent(start.userCode)}`);
      return start;
    },
  };

  const app = new Proxy(
    {},
    {
      get:
        (_target, method: string) =>
        async (...args: unknown[]) =>
          method in local ? local[method](...(args as never[])) : call(method, args),
    },
  );

  let listeners: Listener[] = [];
  new EventSource("/api/events").onmessage = (msg) => {
    const hit = listeners.filter((l) => l.event === msg.data);
    hit.forEach((l) => {
      l.cb();
      if (l.left > 0) l.left--;
    });
    listeners = listeners.filter((l) => l.left !== 0);
  };

  const runtime = {
    EventsOnMultiple(event: string, cb: Listener["cb"], max: number) {
      const l = { event, cb, left: max };
      listeners.push(l);
      return () => {
        listeners = listeners.filter((x) => x !== l);
      };
    },
    EventsOff(...events: string[]) {
      listeners = listeners.filter((l) => !events.includes(l.event));
    },
    BrowserOpenURL: openURL,
    // shortcut: dropped folders are skipped (browsers expose them only
    // through the entries API); use "Choose a folder…" — upgrade if asked.
    OnFileDrop(cb: DropCallback) {
      onDrop = (e) => {
        e.preventDefault();
        dropped = [...(e.dataTransfer?.files ?? [])].filter((f) => f.size > 0 || f.type);
        if (dropped.length > 0) cb(e.clientX, e.clientY, dropped.map((f) => f.name));
      };
      window.addEventListener("drop", onDrop);
    },
    OnFileDropOff() {
      if (onDrop) window.removeEventListener("drop", onDrop);
      onDrop = null;
    },
  };

  Object.assign(window, { go: { main: { App: app } }, runtime });
}
