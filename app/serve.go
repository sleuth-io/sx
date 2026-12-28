package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// Web mode ("sx-app serve") runs the same App behind HTTP instead of the
// Wails bridge, so the interface can be opened in a browser. The process
// serves ONE user: its state is the sx config directory, exactly as on the
// desktop. See docs/app-web.md.

// webMethods is the allow-list of App methods callable over HTTP. Anything
// that opens a native dialog, reads or writes caller-chosen paths on the
// serving machine, shells out to local tools, or installs into local AI
// clients stays out: in web mode the caller is remote and the filesystem is
// not theirs. TestWebMethodsClassified fails on an unclassified method.
var webMethods = map[string]bool{
	"AddAssetInstallation": true, "AddAssetRepoScope": true,
	"AddCollectionInstallation": true, "AddCollectionRepoScope": true,
	"AddTeamMember": true, "AppVersion": true,
	"CachedPluginPolicy": true, "CachedVaultPlugins": true,
	"CanInstallForEveryone": true, "CancelSleuthLogin": true,
	"ClearLibraryIcon": true, "CompleteSleuthLogin": true,
	"ConsolidateAssets": true, "CreateBlankDraft": true, "CreateBot": true,
	"CreateCollection": true, "CreateDraftFromAsset": true,
	"CreateDraftFromFiles": true, "CreateTeam": true, "DeleteAssets": true,
	"DeleteBot": true, "DeleteCollection": true, "DeleteTeam": true,
	"DescribeLibraryRemoval": true, "DiffDraft": true, "DiscardDraft": true,
	"GetAsset": true, "GetAssetInstallations": true,
	"GetCollectionInstallations": true, "GetDraft": true,
	"GetMarketplaceURL": true, "GetPluginPolicy": true, "GetSettings": true,
	"GetVaultInfo": true, "HasIdentity": true,
	"InstallMarketplaceExtension": true, "ListAssets": true, "ListBots": true,
	"ListCollections": true, "ListDrafts": true, "ListKnownRepos": true,
	"ListTeams": true, "ListVaultBots": true, "ListVaultPlugins": true,
	"PersonalAssets": true, "PluginAuditEvents": true,
	"PluginAuditEventsSince": true, "PluginBenchmarksAdd": true,
	"PluginBenchmarksLatest": true, "PluginBenchmarksList": true,
	"PluginConsents": true, "PluginCurrentUser": true, "PluginDecisions": true,
	"PluginLoadData": true, "PluginQualityAdd": true, "PluginQualityGet": true,
	"PluginQualityLatest": true, "PluginQualityReevaluate": true,
	"PluginSaveData": true, "PluginSecretGet": true, "PluginSecretSet": true,
	"PluginSharedLoad": true, "PluginSharedSave": true, "PluginTeams": true,
	"PluginUsageEvents": true, "PluginUsageEventsSince": true,
	"PluginUserStats": true, "PluginWriteMetadata": true, "PublishDraft": true,
	"RemoveAssetInstallationRow": true, "RemoveCollectionInstallationRow": true,
	"RemoveExtensionAsset": true, "RemoveLibrary": true, "RemoveTeamMember": true,
	"RenameCollection": true, "RenameTeam": true, "RepoAssets": true,
	"RestoreRevision": true, "SearchAssetContent": true,
	"SearchMarketplace": true, "SetAssetPersonal": true,
	"SetAssetTeamSharing": true, "SetBotTeam": true,
	"SetCollectionMembership": true, "SetCollectionMembershipBulk": true,
	"SetCollectionTeamSharing": true, "SetLibraryActive": true,
	"SetLibraryRepoTracking": true, "SetPluginConsent": true,
	"SetPluginDecision": true, "SetTeamAdmin": true, "SetTeamRepository": true,
	"ShareExtensionWithLibrary": true, "StartSleuthLogin": true,
	"SwitchProfile": true, "SyncAITools": true, "TeamAssets": true,
	"UpdateBotDescription": true, "UpdateDraft": true,
	"VaultSupportsExtensions": true,
}

// desktopOnlyMethods are refused in web mode (see webMethods).
var desktopOnlyMethods = map[string]bool{
	// Native dialogs and caller-chosen local paths. Uploads and downloads
	// have browser equivalents under /api/.
	"AddExtensionFromFolder": true, "ChooseLibraryIcon": true,
	"CreateDraftFromPaths": true, "DownloadAsset": true,
	"ExportCollectionBundle": true, "ImportDraftsFromFolder": true,
	"PickDirectory": true, "PickFilesForDraft": true, "PickFolderForDraft": true,
	// Libraries backed by local folders, git or the gh CLI on this machine,
	// and a marketplace URL the server would clone.
	"AddLibrary": true, "AvailableRepoName": true, "CreateGitRepo": true,
	"GitHubAccount": true, "GitStatus": true, "ListGitRepos": true,
	"ListSyncFolders": true, "SetMarketplaceURL": true, "SetupGitVault": true,
	"SetupLocalVault": true, "SetupSharedFolderVault": true,
	// AI clients, providers and keys on this machine.
	"InstalledAssets": true, "ListAIClients": true, "LLMComplete": true,
	"LLMSetAPIKey": true, "LLMSetConfig": true, "LLMStatus": true, "LLMTest": true,
	// Window, menu and self-update.
	"CheckForUpdate": true, "CheckForUpdatesInteractively": true,
	"HideApp": true, "OpenSettings": true, "Quit": true, "ShowAbout": true,
}

const maxWebBodyBytes = 32 << 20

// webServer is the HTTP face of one App.
type webServer struct {
	app *App
	// vaultURL, when set, is the only server the sign-in flow may contact.
	vaultURL string
	// allowedHosts are the Host header values accepted; nil accepts any
	// (unix-socket listeners, where a proxy in front owns that check).
	allowedHosts []string
	assets       fs.FS

	mu   sync.Mutex
	subs map[chan string]struct{}
}

// emit fans an App event out to every connected browser tab.
func (s *webServer) emit(event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- event:
		default: // a stalled tab must not block the App
		}
	}
}

func (s *webServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/call/{method}", s.handleCall)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/drafts/upload", s.handleUpload)
	mux.HandleFunc("GET /api/download/asset", s.handleDownloadAsset)
	mux.HandleFunc("GET /api/download/collection", s.handleDownloadCollection)
	mux.HandleFunc("GET /", s.handleStatic)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.requestAllowed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// requestAllowed rejects cross-site and DNS-rebinding requests: the server
// has no sign-in of its own, so a page on another origin must not be able
// to drive it through the user's browser.
func (s *webServer) requestAllowed(r *http.Request) bool {
	if s.allowedHosts != nil && !slices.Contains(s.allowedHosts, hostOnly(r.Host)) {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	// Browsers cannot attach a custom header cross-site without a CORS
	// preflight, which this server never grants.
	if r.Method != http.MethodGet && r.Header.Get("X-Sx-Web") == "" {
		return false
	}
	return true
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

func writeWebJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeWebError(w http.ResponseWriter, status int, err error) {
	writeWebJSON(w, status, map[string]string{"error": err.Error()})
}

var errorType = reflect.TypeFor[error]()

// handleCall invokes one allow-listed App method. The body is the JSON
// array of its arguments; the reply is {"result": …} or {"error": "…"},
// mirroring what the Wails bridge resolves or rejects with.
func (s *webServer) handleCall(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("method")
	if !webMethods[name] {
		writeWebError(w, http.StatusForbidden, fmt.Errorf("%s is not available in the web app", name))
		return
	}
	method := reflect.ValueOf(s.app).MethodByName(name)
	if !method.IsValid() {
		writeWebError(w, http.StatusNotFound, fmt.Errorf("unknown method %s", name))
		return
	}
	var raw []json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebBodyBytes)).Decode(&raw); err != nil {
		writeWebError(w, http.StatusBadRequest, fmt.Errorf("invalid arguments: %w", err))
		return
	}
	mt := method.Type()
	if len(raw) != mt.NumIn() {
		writeWebError(w, http.StatusBadRequest, fmt.Errorf("%s takes %d arguments, got %d", name, mt.NumIn(), len(raw)))
		return
	}
	args := make([]reflect.Value, len(raw))
	for i, rawArg := range raw {
		arg := reflect.New(mt.In(i))
		if err := json.Unmarshal(rawArg, arg.Interface()); err != nil {
			writeWebError(w, http.StatusBadRequest, fmt.Errorf("argument %d: %w", i+1, err))
			return
		}
		args[i] = arg.Elem()
	}
	s.pinVaultURL(name, args)

	var result any
	for _, out := range method.Call(args) {
		if out.Type() == errorType {
			if err, _ := reflect.TypeAssert[error](out); err != nil {
				writeWebError(w, http.StatusInternalServerError, err)
				return
			}
			continue
		}
		result = out.Interface()
	}
	writeWebJSON(w, http.StatusOK, map[string]any{"result": result})
}

// pinVaultURL forces the sign-in flow onto the configured server, so a
// caller cannot make this machine send requests to a URL of their choice.
func (s *webServer) pinVaultURL(name string, args []reflect.Value) {
	if s.vaultURL != "" && (name == "StartSleuthLogin" || name == "CompleteSleuthLogin") {
		args[0] = reflect.ValueOf(s.vaultURL)
	}
}

// handleEvents streams App events (server-sent events) to the browser, the
// web stand-in for the Wails event bus.
func (s *webServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan string, 16)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case event := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", event)
			flusher.Flush()
		}
	}
}

// handleUpload is the browser twin of the native file picker and window
// drop: the uploaded files (multipart field "file", filename = path
// relative to the picked folder) are staged in a temp directory and handed
// to the same CreateDraftFromPaths the desktop uses.
func (s *webServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebBodyBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		writeWebError(w, http.StatusBadRequest, err)
		return
	}
	stage, err := os.MkdirTemp("", "sx-web-upload-")
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, err)
		return
	}
	defer os.RemoveAll(stage)

	var rels []string
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeWebError(w, http.StatusBadRequest, err)
			return
		}
		// Not part.FileName(): it strips directories, and a folder upload
		// carries its structure in the name.
		_, params, _ := strings.Cut(part.Header.Get("Content-Disposition"), ";")
		rel := uploadRelPath(params)
		if part.FormName() != "file" || rel == "" {
			writeWebError(w, http.StatusBadRequest, errors.New("invalid upload"))
			return
		}
		dst := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			writeWebError(w, http.StatusInternalServerError, err)
			return
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, err)
			return
		}
		_, copyErr := io.Copy(f, part)
		if err := errors.Join(copyErr, f.Close()); err != nil {
			writeWebError(w, http.StatusBadRequest, err)
			return
		}
		rels = append(rels, rel)
	}
	if len(rels) == 0 {
		writeWebError(w, http.StatusBadRequest, errors.New("nothing was uploaded"))
		return
	}

	// One shared top-level folder is a folder pick; anything else is a
	// flat set of files — the two shapes CreateDraftFromPaths understands.
	top, _, nested := strings.Cut(rels[0], "/")
	paths := []string{filepath.Join(stage, top)}
	if !nested || slices.ContainsFunc(rels, func(rel string) bool { return !strings.HasPrefix(rel, top+"/") }) {
		paths = paths[:0]
		for _, rel := range rels {
			paths = append(paths, filepath.Join(stage, filepath.FromSlash(rel)))
		}
	}
	draft, err := s.app.CreateDraftFromPaths(paths)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, err)
		return
	}
	writeWebJSON(w, http.StatusOK, map[string]any{"result": draft})
}

// uploadRelPath extracts the filename parameter of a Content-Disposition
// header as a clean relative slash path, or "" when it could escape the
// staging directory.
func uploadRelPath(params string) string {
	for param := range strings.SplitSeq(params, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
		if key != "filename" {
			continue
		}
		name, err := url.PathUnescape(strings.Trim(value, `"`))
		if err != nil || strings.ContainsAny(name, "\\\x00") {
			return ""
		}
		rel := path.Clean(name)
		if !fs.ValidPath(rel) || rel == "." {
			return ""
		}
		return rel
	}
	return ""
}

func serveZip(w http.ResponseWriter, filename string, data []byte, err error) {
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	_, _ = w.Write(data)
}

// handleDownloadAsset is the browser twin of DownloadAsset's save dialog.
func (s *webServer) handleDownloadAsset(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	data, err := s.app.latestAssetZip(name)
	serveZip(w, filepath.Base(name)+".zip", data, err)
}

// handleDownloadCollection is the browser twin of ExportCollectionBundle.
func (s *webServer) handleDownloadCollection(w http.ResponseWriter, r *http.Request) {
	name, format := r.URL.Query().Get("name"), r.URL.Query().Get("format")
	data, err := s.app.buildCollectionBundle(name, format)
	serveZip(w, filepath.Base(name+"-"+format)+".zip", data, err)
}

// webBootScript tells the frontend to install its HTTP bridge in place of
// the Wails one (frontend/src/web/bridge.ts).
const webBootScript = "<script>window.__SX_WEB__=true</script>"

// handleStatic serves the embedded frontend. index.html gets the web-mode
// marker injected so one frontend build serves desktop and web alike.
func (s *webServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.FileServerFS(s.assets).ServeHTTP(w, r)
		return
	}
	index, err := fs.ReadFile(s.assets, "index.html")
	if err != nil {
		http.Error(w, "frontend is not built: run `npm run build` in app/frontend, then rebuild", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, strings.Replace(string(index), "<head>", "<head>"+webBootScript, 1))
}

// newWebServer wires an App for web mode.
func newWebServer(app *App, assets fs.FS, vaultURL string, allowedHosts []string) *webServer {
	s := &webServer{
		app:          app,
		vaultURL:     strings.TrimSpace(vaultURL),
		allowedHosts: allowedHosts,
		assets:       assets,
		subs:         map[chan string]struct{}{},
	}
	app.web = s
	if app.ctx == nil {
		app.ctx = context.Background()
	}
	return s
}

// runServe is the "sx-app serve" entry point.
func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8484", "address to listen on: host:port, or unix:/path/to.sock")
	vaultURL := flags.String("vault-url", "", "only allow sign-in to this skills.new-compatible server")
	hosts := flags.String("allow-host", "", "comma-separated extra Host names to accept (the public name behind a proxy)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	dist, err := fs.Sub(assets, "frontend/dist")
	if err != nil {
		return err
	}

	var listener net.Listener
	var allowedHosts []string
	if socket, ok := strings.CutPrefix(*listen, "unix:"); ok {
		_ = os.Remove(socket)
		if listener, err = net.Listen("unix", socket); err != nil {
			return err
		}
		if err := os.Chmod(socket, 0o600); err != nil {
			return err
		}
	} else {
		if listener, err = net.Listen("tcp", *listen); err != nil {
			return err
		}
		allowedHosts = []string{"localhost", "127.0.0.1", "::1"}
		if h := hostOnly(*listen); h != "" && h != "0.0.0.0" && h != "::" {
			allowedHosts = append(allowedHosts, h)
		}
		for h := range strings.SplitSeq(*hosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				allowedHosts = append(allowedHosts, h)
			}
		}
	}

	s := newWebServer(NewApp(), dist, *vaultURL, allowedHosts)
	log.Printf("sx web app listening on %s (no built-in sign-in: keep it on loopback or behind an authenticating proxy)", *listen)
	return http.Serve(listener, s.handler()) //nolint:gosec // no timeouts: sign-in long-polls and events stream
}
