package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const settingsResourceName = "awsteam_settings.test"

// fakeTEAM is an in-memory stand-in for the settings portion of the TEAM API.
//
// TEAM v1.5.1 added a field-level @auth rule to Settings.slackToken. For such
// fields Amplify returns null in every mutation response, whatever the caller's
// permissions, so the value is not leaked to subscribers. Queries made by an
// admin still return the stored value. redactMutations enables that behavior.
type fakeTEAM struct {
	*httptest.Server

	redactMutations bool

	mu       sync.Mutex
	settings map[string]any
}

func newFakeTEAM(t *testing.T, redactMutations bool) *fakeTEAM {
	t.Helper()

	f := &fakeTEAM{redactMutations: redactMutations}

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"access_token": "test", "expires_in": 3600, "token_type": "Bearer"})
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		f.handleGraphQL(t, w, r)
	})

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)

	return f
}

func (f *fakeTEAM) handleGraphQL(t *testing.T, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			Input map[string]any `json:"input"`
		} `json:"variables"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("decoding GraphQL request: %s", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	var data map[string]any

	switch {
	case strings.Contains(req.Query, "__type"):
		data = map[string]any{"__type": map[string]any{"fields": []any{map[string]any{"name": "useOUCache"}}}}
	case strings.Contains(req.Query, "getSettings("):
		data = map[string]any{"getSettings": f.settings}
	case strings.Contains(req.Query, "createSettings("):
		f.settings = map[string]any{"createdAt": time.Now().Format(time.RFC3339Nano)}
		data = map[string]any{"createSettings": f.mutate(req.Variables.Input)}
	case strings.Contains(req.Query, "updateSettings("):
		data = map[string]any{"updateSettings": f.mutate(req.Variables.Input)}
	case strings.Contains(req.Query, "deleteSettings("):
		f.settings = nil
		data = map[string]any{"deleteSettings": map[string]any{"id": "settings"}}
	default:
		t.Errorf("unexpected GraphQL query: %s", req.Query)
	}

	writeJSON(t, w, map[string]any{"data": data})
}

// mutate stores input and returns the mutation response. f.mu must be held.
func (f *fakeTEAM) mutate(input map[string]any) map[string]any {
	maps.Copy(f.settings, input)
	f.settings["modifiedBy"] = "machine"
	f.settings["updatedAt"] = time.Now().Format(time.RFC3339Nano)

	response := maps.Clone(f.settings)
	if f.redactMutations {
		response["slackToken"] = nil
	}

	return response
}

// seed stores the settings record that exists on a fresh TEAM deployment, in
// which slackToken has never been set.
func (f *fakeTEAM) seed() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.settings = map[string]any{
		"id":                        "settings",
		"duration":                  "9",
		"expiry":                    "3",
		"comments":                  true,
		"ticketNo":                  true,
		"approval":                  true,
		"modifiedBy":                "system",
		"sesNotificationsEnabled":   false,
		"snsNotificationsEnabled":   false,
		"slackNotificationsEnabled": false,
		"teamAdminGroup":            "Team-Admin-Group",
		"teamAuditorGroup":          "Team-Auditor-Group",
		"createdAt":                 "2026-01-01T00:00:00Z",
		"updatedAt":                 "2026-01-01T00:00:00Z",
	}
}

// setSlackToken changes the stored token outside of Terraform.
func (f *fakeTEAM) setSlackToken(token any) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.settings["slackToken"] = token
}

func (f *fakeTEAM) checkSlackToken(want string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		f.mu.Lock()
		defer f.mu.Unlock()

		if got := f.settings["slackToken"]; got != want {
			return fmt.Errorf("stored slackToken = %v, want %q", got, want)
		}

		return nil
	}
}

// config renders a settings resource. An empty slackToken omits the attribute.
func (f *fakeTEAM) config(duration int, slackToken string) string {
	var tokenAttr string
	if slackToken != "" {
		tokenAttr = fmt.Sprintf("slack_token = %q", slackToken)
	}

	return fmt.Sprintf(`
provider "awsteam" {
  client_id      = "test"
  client_secret  = "test"
  graph_endpoint = "%[1]s/graphql"
  token_endpoint = "%[1]s/token"
}

resource "awsteam_settings" "test" {
  team_admin_group   = "Team-Admin-Group"
  team_auditor_group = "Team-Auditor-Group"
  duration           = %[2]d
  expiry             = 5
  %[3]s
}
`, f.URL, duration, tokenAttr)
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encoding response: %s", err)
	}
}

// runSettingsTest runs a test against both slackToken behaviors of the TEAM API.
func runSettingsTest(t *testing.T, steps func(f *fakeTEAM) []resource.TestStep) {
	t.Helper()

	for name, redactMutations := range map[string]bool{
		"before TEAM v1.5.1": false,
		"since TEAM v1.5.1":  true,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTEAM(t, redactMutations)

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps:                    steps(f),
			})
		})
	}
}

// https://github.com/awsteam-contrib/terraform-provider-awsteam/issues/105
func TestSettingsResource_slackTokenImportUnset(t *testing.T) {
	runSettingsTest(t, func(f *fakeTEAM) []resource.TestStep {
		f.seed()

		return []resource.TestStep{
			{
				Config:             f.config(5, ""),
				ResourceName:       settingsResourceName,
				ImportState:        true,
				ImportStateId:      "settings",
				ImportStatePersist: true,
			},
			{
				Config: f.config(5, ""),
				Check:  resource.TestCheckResourceAttr(settingsResourceName, "slack_token", ""),
			},
		}
	})
}

func TestSettingsResource_slackTokenCreateUpdate(t *testing.T) {
	runSettingsTest(t, func(f *fakeTEAM) []resource.TestStep {
		check := func(want string) resource.TestCheckFunc {
			return resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(settingsResourceName, "slack_token", want),
				f.checkSlackToken(want),
			)
		}

		return []resource.TestStep{
			{Config: f.config(5, "xoxb-one"), Check: check("xoxb-one")},
			{
				ResourceName:      settingsResourceName,
				ImportState:       true,
				ImportStateVerify: true,
			},
			// Changing another attribute keeps the token.
			{Config: f.config(6, "xoxb-one"), Check: check("xoxb-one")},
			{Config: f.config(6, "xoxb-two"), Check: check("xoxb-two")},
			{Config: f.config(6, ""), Check: check("")},
		}
	})
}

// A token changed or removed outside of Terraform must be detected and repaired.
func TestSettingsResource_slackTokenDrift(t *testing.T) {
	for name, drifted := range map[string]any{
		"changed": "xoxb-other",
		"emptied": "",
		"removed": nil,
	} {
		t.Run(name, func(t *testing.T) {
			runSettingsTest(t, func(f *fakeTEAM) []resource.TestStep {
				return []resource.TestStep{
					{Config: f.config(5, "xoxb-one")},
					{
						PreConfig: func() { f.setSlackToken(drifted) },
						Config:    f.config(5, "xoxb-one"),
						Check:     f.checkSlackToken("xoxb-one"),
					},
				}
			})
		})
	}
}
