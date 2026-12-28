package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// Every exported App method must be classified as web-callable or
// desktop-only, so a new bridge method is never reachable over HTTP (or
// silently missing from the web app) by accident.
func TestWebMethodsClassified(t *testing.T) {
	appType := reflect.TypeFor[*App]()
	seen := map[string]bool{}
	for m := range appType.Methods() {
		seen[m.Name] = true
		if webMethods[m.Name] == desktopOnlyMethods[m.Name] {
			t.Errorf("App.%s must be in exactly one of webMethods and desktopOnlyMethods (app/serve.go)", m.Name)
		}
	}
	for name := range webMethods {
		if !seen[name] {
			t.Errorf("webMethods lists %s, which is not an App method", name)
		}
	}
	for name := range desktopOnlyMethods {
		if !seen[name] {
			t.Errorf("desktopOnlyMethods lists %s, which is not an App method", name)
		}
	}
}

func newTestWebServer(t *testing.T, hosts []string) (*webServer, http.Handler) {
	t.Helper()
	t.Setenv("SX_CONFIG_DIR", t.TempDir())
	t.Setenv("SX_CACHE_DIR", t.TempDir())
	assets := fstest.MapFS{"index.html": {Data: []byte("<html><head></head></html>")}}
	s := newWebServer(newTestApp(t), assets, "", hosts)
	return s, s.handler()
}

func webCall(h http.Handler, method, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://localhost/api/call/"+method, strings.NewReader(body))
	req.Header.Set("X-Sx-Web", "1")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebCall(t *testing.T) {
	_, h := newTestWebServer(t, nil)

	rec := webCall(h, "GetVaultInfo", "[]", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetVaultInfo: status %d: %s", rec.Code, rec.Body)
	}
	var ok struct {
		Result VaultInfo `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ok); err != nil {
		t.Fatal(err)
	}
	if ok.Result.Configured {
		t.Errorf("fresh config dir reported a configured vault: %+v", ok.Result)
	}

	// An App error comes back as {"error": …}, like a Wails rejection.
	rec = webCall(h, "SwitchProfile", `["nope"]`, nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"error"`) {
		t.Errorf("SwitchProfile(nope): status %d body %s", rec.Code, rec.Body)
	}

	for name, tc := range map[string]struct {
		method, body string
		want         int
	}{
		"desktop-only method": {"CreateDraftFromPaths", `[["/etc/passwd"]]`, http.StatusForbidden},
		"unexported method":   {"resetVault", `[]`, http.StatusForbidden},
		"wrong arg count":     {"SwitchProfile", `[]`, http.StatusBadRequest},
		"wrong arg type":      {"SwitchProfile", `[1]`, http.StatusBadRequest},
		"not an array":        {"SwitchProfile", `{}`, http.StatusBadRequest},
	} {
		if rec := webCall(h, tc.method, tc.body, nil); rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", name, rec.Code, tc.want, rec.Body)
		}
	}
}

func TestWebRequestGuards(t *testing.T) {
	_, h := newTestWebServer(t, []string{"localhost"})

	if rec := webCall(h, "GetVaultInfo", "[]", map[string]string{"Origin": "http://localhost"}); rec.Code != http.StatusOK {
		t.Errorf("same-origin call: status %d", rec.Code)
	}
	if rec := webCall(h, "GetVaultInfo", "[]", map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin call: status %d, want 403", rec.Code)
	}
	if rec := webCall(h, "GetVaultInfo", "[]", map[string]string{"X-Sx-Web": ""}); rec.Code != http.StatusForbidden {
		t.Errorf("call without the bridge header: status %d, want 403", rec.Code)
	}
	// DNS rebinding: the attacker's name resolves here, Origin matches Host.
	req := httptest.NewRequest(http.MethodPost, "http://evil.example/api/call/GetVaultInfo", strings.NewReader("[]"))
	req.Header.Set("X-Sx-Web", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("unknown Host: status %d, want 403", rec.Code)
	}
}

func TestWebPinsVaultURL(t *testing.T) {
	s, _ := newTestWebServer(t, nil)
	s.vaultURL = "https://vault.example"
	args := []reflect.Value{reflect.ValueOf("https://attacker.example")}
	s.pinVaultURL("StartSleuthLogin", args)
	if got := args[0].String(); got != "https://vault.example" {
		t.Errorf("sign-in server = %q, want the pinned one", got)
	}
}

func TestWebIndexCarriesWebMarker(t *testing.T) {
	_, h := newTestWebServer(t, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), "<head>"+webBootScript) {
		t.Errorf("index.html lacks the web-mode marker: %s", rec.Body)
	}
}

func uploadRequest(t *testing.T, files map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, content := range files {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
		part, err := mw.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write([]byte(content))
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/drafts/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Sx-Web", "1")
	return req
}

func TestWebUploadFolderBecomesDraft(t *testing.T) {
	_, h := newTestWebServer(t, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, uploadRequest(t, map[string]string{
		url.PathEscape("my-skill/SKILL.md"):      "---\nname: my-skill\ndescription: d\n---\nbody\n",
		url.PathEscape("my-skill/refs/notes.md"): "notes\n",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: status %d: %s", rec.Code, rec.Body)
	}
	var out struct {
		Result Draft `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Result.Name != "my-skill" || len(out.Result.Files) != 2 {
		t.Errorf("draft = %q with %d files, want my-skill with 2", out.Result.Name, len(out.Result.Files))
	}
}

func TestWebUploadRejectsEscapingPaths(t *testing.T) {
	_, h := newTestWebServer(t, nil)
	for _, name := range []string{"../evil.md", "/etc/passwd", url.PathEscape("a/../../evil.md"), `a\..\evil.md`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, uploadRequest(t, map[string]string{name: "x"}))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("upload %q: status %d, want 400", name, rec.Code)
		}
	}
}

func TestWebModeKeepsWorkOffTheServer(t *testing.T) {
	s, _ := newTestWebServer(t, nil)
	// No install pipeline runs on the serving machine.
	if msg, err := s.app.SyncAITools(); err != nil || !strings.Contains(msg, "sx install") {
		t.Errorf("SyncAITools in web mode = %q, %v", msg, err)
	}
}
