# Running the app in a browser (`sx-app serve`)

The desktop app can also serve its interface over HTTP, so a library can be
browsed and managed from a browser: on a remote or headless machine, or hosted
for a team.

```bash
cd app/frontend && npm ci && npm run build && cd ../..
go build -o sx-app ./app        # no Wails toolchain or cgo needed for serve
./sx-app serve                  # http://127.0.0.1:8484
```

It is the same frontend build and the same Go `App` as the desktop. Only the
transport differs: the generated Wails bindings call `window.go.main.App.*`,
and in web mode `app/frontend/src/web.ts` backs that object with HTTP calls to
the server in `app/serve.go`.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--listen` | `127.0.0.1:8484` | `host:port`, or `unix:/path/to.sock` (created `0600`) |
| `--vault-url` | none | Only allow sign-in to this skills.new-compatible server |
| `--allow-host` | none | Extra `Host` names to accept, comma-separated (the public name behind a proxy) |

## One process, one user

A `serve` process acts as one person. Its state — profiles and tokens, drafts,
extension data — lives in the sx config directory, exactly as for the desktop
app and the CLI ([environment variables](environment-variables.md)).

**There is no sign-in on the HTTP server itself.** Anyone who can reach it acts
as that user. Keep it on loopback or a unix socket, or put an authenticating
proxy in front.

To host the interface for several people, run one process per signed-in user,
each with its own `SX_CONFIG_DIR` and `SX_CACHE_DIR`, and route each user to
their process. Who the user is, and how their profile gets its vault token, is
the host's decision:

- let the user sign in from the app (the device flow; pin the server with
  `--vault-url`), or
- write the profile into the user's config directory before starting the
  process, with a token the host obtained for that user.

## What differs from the desktop

The browser user is remote, so nothing in web mode touches the serving
machine on their behalf.

| Desktop | Web |
|---|---|
| Native file and folder pickers, window drop | Browser picker and drop, uploaded to the server (dropped folders are skipped; use "Choose a folder…") |
| Save dialogs (download asset, export collection) | Browser download |
| Local-folder, shared-folder and git libraries | Not offered; libraries are added by signing in |
| Sync into the AI tools on this machine | Not offered; run `sx install` on your own machine |
| AI provider settings, auto-update, native menu | Not offered |

On the server this is an allow-list: `webMethods` in `app/serve.go` names
every `App` method callable over HTTP, and everything else is refused. A new
`App` method must be added to `webMethods` or `desktopOnlyMethods`
(`TestWebMethodsClassified` fails otherwise). Put a method in `webMethods`
only if it is safe for a remote caller: no native dialogs, no caller-chosen
paths or URLs used on the serving machine, no local tools.

The server also refuses cross-site requests (`Origin` must match `Host`, and
calls must carry the bridge's `X-Sx-Web` header) and, on TCP listeners,
requests for an unexpected `Host` (DNS rebinding).

## HTTP surface

| Route | Purpose |
|---|---|
| `POST /api/call/{Method}` | Call an `App` method. Body: JSON array of arguments. Reply: `{"result": …}` or `{"error": "…"}` |
| `GET /api/events` | Server-sent events, the stand-in for the Wails event bus |
| `POST /api/drafts/upload` | Multipart files (`file` parts) → a new draft |
| `GET /api/download/asset?name=` | Latest revision of an asset as a zip |
| `GET /api/download/collection?name=&format=` | Collection bundle as a zip |
| `GET /` | The frontend |

These routes are an internal contract between `serve.go` and `web.ts`, not a
public API; they change with the `App` methods.
