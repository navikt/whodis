package application

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRepositoryRoutesRejectInvalidIdentities(t *testing.T) {
	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	app := &App{}
	app.loadRoutes()

	for _, endpoint := range []string{"owners", "slackchannels"} {
		for _, identity := range []string{
			"other/whodis",
			"navikt/repo%3Fquery",
			"navikt/repo%23fragment",
			"navikt/other%2Frepo",
			"navikt/.",
			"navikt/..",
			"navikt/" + strings.Repeat("a", 101),
			"repo%3Fquery",
			strings.Repeat("a", 101),
		} {
			path := "/repository/" + identity + "/" + endpoint
			t.Run(path, func(t *testing.T) {
				w := httptest.NewRecorder()
				app.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
				}
				if got := w.Header().Get("Content-Type"); got != "application/problem+json" {
					t.Errorf("expected problem details, got %q", got)
				}
				var problem struct {
					Type   string `json:"type"`
					Title  string `json:"title"`
					Status int    `json:"status"`
					Detail string `json:"detail"`
					Code   string `json:"code"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil {
					t.Fatal(err)
				}
				if problem.Type != "about:blank" || problem.Title != "Invalid repository" ||
					problem.Status != http.StatusBadRequest || problem.Detail == "" ||
					problem.Code != "invalid_repository" {
					t.Errorf("unexpected problem details: %+v", problem)
				}
			})
		}
	}
}

func TestLegacyRepositoryRoute(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/repository/Some.Repo/owners", nil)
	request.SetPathValue("repoName", "Some.Repo")
	called := false
	legacyRepositoryRoute(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.PathValue("owner") != "navikt" || r.PathValue("repoName") != "Some.Repo" {
			t.Errorf("unexpected legacy identity: %s/%s", r.PathValue("owner"), r.PathValue("repoName"))
		}
	})(httptest.NewRecorder(), request)
	if !called {
		t.Fatal("legacy adapter did not call the canonical handler")
	}
}

func TestRouteNotFound(t *testing.T) {
	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	app := &App{}
	app.loadRoutes()

	for _, path := range []string{
		"/repository/example/ownerss",
		"/unknown",
		"/nais/example/repositories/unknown",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			app.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

			if w.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d", w.Code)
			}
			if got := w.Header().Get("Content-Type"); got != "application/problem+json" {
				t.Errorf("expected problem details content type, got %q", got)
			}
			var problem struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &problem); err != nil {
				t.Fatal(err)
			}
			if problem.Code != "route_not_found" {
				t.Errorf("expected route_not_found, got %q", problem.Code)
			}
		})
	}

	t.Run("unsupported method remains 405", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/repository/example/owners", nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("expected 405, got %d", w.Code)
		}
	})
	t.Run("existing route remains available", func(t *testing.T) {
		w := httptest.NewRecorder()
		app.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusOK {
			t.Errorf("expected 200, got %d", w.Code)
		}
	})
}

func TestEnvVarsArePutInTheCorrectConfigProp(t *testing.T) {
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "pk")
	t.Setenv("GITHUB_APP_CLIENT_ID", "cid")
	t.Setenv("GITHUB_APP_INSTALLATION_ID", "aid")
	t.Setenv("NAIS_SERVICE_ACCOUNT_TOKEN_PATH", "thepath")
	t.Setenv("GITHUB_TEAMS_TO_SKIP", "first,second")
	t.Setenv("GITHUB_API_URL", "")
	t.Setenv("NAIS_API_URL", "")
	t.Setenv("TEAMKATALOGEN_URL", "")

	expected := &config{
		AppPrivateKeyPem:   "pk",
		AppClientID:        "cid",
		AppInstallationID:  "aid",
		NaisApiKeyLocation: "thepath",
		GitHubTeamsToSkip:  []string{"first", "second"},
		GitHubAPIURL:       "https://api.github.com",
		NaisAPIURL:         "https://console.nav.cloud.nais.io/graphql",
		TeamkatalogenURL:   "http://team-catalog-backend.org",
	}

	actual, err := configFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expected, actual) {
		t.Fatalf("Env vars end up in the wrong config prop: %v", actual)
	}
}

func TestConfiguredUpstreamsServeOwnershipRoutes(t *testing.T) {
	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	var mu sync.Mutex
	seen := map[string]bool{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/github/app/installations/local/access_tokens":
			fmt.Fprintf(w, `{"token":"local-token","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/github":
			fmt.Fprint(w, `{}`)
		case "/github/graphql":
			fmt.Fprint(w, `{"data":{"organization":{"samlIdentityProvider":{"externalIdentities":{"edges":[{"node":{"user":{"login":"owner-team"},"samlIdentity":{"emails":[{"value":"local@example.test"}]}}}],"pageInfo":{"hasNextPage":false}}}}}}`)
		case "/github/orgs/navikt/members":
			fmt.Fprint(w, `[{"login":"local-admin"}]`)
		case "/github/repos/navikt/demo/teams":
			fmt.Fprint(w, `[{"slug":"owner-team","permission":"admin"}]`)
		case "/github/orgs/navikt/teams/owner-team/repos":
			fmt.Fprint(w, `[{"full_name":"navikt/github-only"},{"full_name":"navikt/demo"}]`)
		case "/nais/query/":
			if r.Header.Get("Authorization") != "Bearer local-nais-token" {
				t.Error("missing Nais token")
			}
			var body struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if strings.Contains(body.Query, "teams(first:") {
				fmt.Fprint(w, `{"data":{"teams":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
			} else {
				fmt.Fprint(w, `{"data":{"team":{"slug":"owner-team","members":{"nodes":[]},"repositories":{"nodes":[{"name":"navikt/demo"}],"pageInfo":{"hasNextPage":false}}}}}`)
			}
		case "/teamkatalogen/member/membership/byUserEmail":
			if r.URL.Query().Get("email") != "local@example.test" {
				t.Errorf("unexpected membership lookup: %s", r.URL)
			}
			fmt.Fprint(w, `{"teams":[{"slackChannel":"#local","status":"ACTIVE"}]}`)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	key, err := os.ReadFile(filepath.Join("..", "..", "testfiles", "private_key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("local-nais-token"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(key))
	t.Setenv("GITHUB_APP_CLIENT_ID", "local")
	t.Setenv("GITHUB_APP_INSTALLATION_ID", "local")
	t.Setenv("NAIS_SERVICE_ACCOUNT_TOKEN_PATH", tokenPath)
	t.Setenv("GITHUB_TEAMS_TO_SKIP", "")
	t.Setenv("GITHUB_API_URL", upstream.URL+"/github/")
	t.Setenv("NAIS_API_URL", upstream.URL+"/nais/query/")
	t.Setenv("TEAMKATALOGEN_URL", upstream.URL+"/teamkatalogen/")

	app, err := New()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !app.ghClient.SemiStaticDataIsLoaded() {
		if time.Now().After(deadline) {
			t.Fatal("configured GitHub upstream did not populate readiness data")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := app.ghClient.Ping(); err != nil {
		t.Fatalf("startup GitHub ping: %v", err)
	}

	for _, tt := range []struct {
		path string
		want []string
	}{
		{"/repository/navikt/demo/owners", []string{"owner-team"}},
		{"/repository/demo/owners", []string{"owner-team"}},
		{"/nais/owner-team/repositories", []string{"navikt/demo", "navikt/github-only"}},
		{"/repository/navikt/demo/slackchannels", []string{"#local"}},
	} {
		t.Run(tt.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			app.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			var got []string
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/github", "/github/graphql", "/github/orgs/navikt/members", "/nais/query/", "/teamkatalogen/member/membership/byUserEmail"} {
		if !seen[path] {
			t.Errorf("configured upstream was not called: %s", path)
		}
	}
}
