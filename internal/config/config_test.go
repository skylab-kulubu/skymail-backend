package config

import (
	"testing"

	"github.com/skylab-kulubu/skymail-backend/pkg/validator"
	"github.com/spf13/viper"
)

func load(t *testing.T, env map[string]string) (Config, error) {
	t.Helper()
	viper.Reset()
	t.Chdir(t.TempDir()) // no .env
	for _, key := range []string{"DATABASE_URL", "KEYCLOAK_REALM_URL", "KEYCLOAK_CLIENT_ID", "SKYMAIL_GRAPH", "APP_PORT"} {
		t.Setenv(key, env[key])
	}
	return LoadConfig(validator.NewStructValidator())
}

var valid = map[string]string{
	"DATABASE_URL":       "postgres://skymail@localhost/skymail",
	"KEYCLOAK_REALM_URL": "https://e.yildizskylab.com/realms/e-skylab/",
	"SKYMAIL_GRAPH":      "fake",
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := load(t, valid)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.KeycloakClientID != "skymail" || cfg.AppPort != 3000 || cfg.Graph != GraphFake {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.KeycloakRealmURL != "https://e.yildizskylab.com/realms/e-skylab" {
		t.Fatalf("realm URL keeps its trailing slash: %q", cfg.KeycloakRealmURL)
	}
}

func TestLoadConfigRefusesAMissingOrUnknownGraphMode(t *testing.T) {
	for _, graph := range []string{"", "off", "Graph"} {
		env := map[string]string{}
		for k, v := range valid {
			env[k] = v
		}
		env["SKYMAIL_GRAPH"] = graph
		if _, err := load(t, env); err == nil {
			t.Fatalf("SKYMAIL_GRAPH=%q was accepted", graph)
		}
	}
}

func TestLoadConfigNeedsTheDatabaseAndTheRealm(t *testing.T) {
	for _, missing := range []string{"DATABASE_URL", "KEYCLOAK_REALM_URL"} {
		env := map[string]string{}
		for k, v := range valid {
			if k != missing {
				env[k] = v
			}
		}
		if _, err := load(t, env); err == nil {
			t.Fatalf("started without %s", missing)
		}
	}
}
