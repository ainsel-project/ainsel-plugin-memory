package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// signedServer mounts every route behind a verifier keyed by a fresh key directory.
// Each caller route answers with the caller it was handed, so a test can see both that
// the request got through and who it got through as.
func signedServer(t *testing.T) (http.Handler, []byte) {
	t.Helper()
	dir := t.TempDir()
	key := bytes.Repeat([]byte("k"), 32)
	if err := os.WriteFile(filepath.Join(dir, "current"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, _ := hub.CallerFromRequest(r)
		if r.Header.Get("X-Ainsel-Context") != "" {
			t.Errorf("%s: the unsigned context header reached the handler", r.URL.Path)
		}
		_, _ = w.Write([]byte(caller.Kind + ":" + caller.Sub))
	})
	return New(Config{
		ManifestJSON:    []byte(`{"id":"memory"}`),
		API:             echo,
		Setup:           echo,
		MCP:             echo,
		ContextVerifier: hub.NewContextVerifier("memory", dir),
	}), key
}

func signToken(t *testing.T, material []byte, audience string) string {
	t.Helper()
	k, err := hub.NewKey(material)
	if err != nil {
		t.Fatal(err)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": hub.ContextTokenIssuer, "aud": audience, "exp": time.Now().Add(time.Minute).Unix(),
		"pluginId": audience, "kind": "user", "sub": "user-1",
	})
	token.Header["kid"] = k.ID
	signed, err := token.SignedString(k.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestSignedContextGuardsEveryCallerRoute(t *testing.T) {
	h, key := signedServer(t)
	routes := []struct{ method, path string }{
		{"GET", apiBasePath + "/summaries"},
		{"POST", apiBasePath + "/setup/install"},
		{"POST", "/mcp"},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			// An unsigned request is refused even when it carries the legacy header:
			// on 1.2 that header is what anybody could write.
			req := httptest.NewRequest(route.method, route.path, nil)
			req.Header.Set("X-Ainsel-Context", "eyJraW5kIjoidXNlciIsInN1YiI6ImV2ZSJ9")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("unsigned: status %d, want 401", rec.Code)
			}

			// A token for another plugin is refused too: the audience binds it here.
			req = httptest.NewRequest(route.method, route.path, nil)
			req.Header.Set(hub.ContextTokenHeader, signToken(t, key, "github"))
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("other plugin's token: status %d, want 401", rec.Code)
			}

			req = httptest.NewRequest(route.method, route.path, nil)
			req.Header.Set(hub.ContextTokenHeader, signToken(t, key, "memory"))
			req.Header.Set("X-Ainsel-Context", "eyJraW5kIjoidXNlciIsInN1YiI6ImV2ZSJ9")
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != "user:user-1" {
				t.Errorf("signed: %d %q, want 200 as the token's caller user-1", rec.Code, rec.Body.String())
			}
		})
	}
}

// The routes that name nobody stay open: the hub reads the manifest before the
// plugin has a key, and the kubelet probes health with no token at all.
func TestSignedContextLeavesManifestAndHealthOpen(t *testing.T) {
	h, _ := signedServer(t)
	for _, path := range []string{"/ainsel-plugin.json", "/healthz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", path, rec.Code)
		}
	}
}
