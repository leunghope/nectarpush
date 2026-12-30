package main

import (
	"context"
	"strings"
	"testing"
)

func isolationConfig(engine, rawURL string) config {
	return config{databaseURL: rawURL, expect: engine, confirm: "1", token: "round-token"}
}

func TestE2eIsolationAcceptsSingleExternalTarget(t *testing.T) {
	for _, tc := range []struct {
		engine string
		url    string
	}{
		{"mysql", "mysql://user:secret@127.0.0.1:3306/np_e2e_mysql?tls=false"},
		{"postgres", "postgresql://user:secret@localhost/np_e2e_pg?sslmode=disable"},
	} {
		cfg := isolationConfig(tc.engine, tc.url)
		if err := validateE2eDatabaseIsolation(cfg, isolationEnvironForTest(map[string]string{})); err != nil {
			t.Fatalf("%s standalone target should pass: %v", tc.engine, err)
		}
	}
}

func TestE2eIsolationAcceptsDistinctDatabasesOnSameServer(t *testing.T) {
	cfg := isolationConfig("mysql", "mysql://u:p@127.0.0.1:3306/np_e2e_r1")
	environ := isolationEnvironForTest(map[string]string{
		"NP_TEST_MYSQL_URL":    "mysql://u:p@127.0.0.1:3306/np_test_other",
		"NP_E2E_MYSQL_URL_R1":  "mysql://u:p@localhost:3306/np_e2e_r1",
		"NP_E2E_MYSQL_URL_R2":  "mysql://u:p@localhost:3306/np_e2e_r2",
		"NP_E2E_CURRENT_ROUND": "1",
	})
	if err := validateE2eDatabaseIsolation(cfg, environ); err != nil {
		t.Fatalf("distinct databases should be allowed: %v", err)
	}
}

func TestE2eIsolationRejectsCrossSuiteAliases(t *testing.T) {
	cases := []struct {
		engine string
		target string
		envKey string
		envURL string
	}{
		{"mysql", "mysql://u:p@127.0.0.1:3306/np_e2e_target", "NP_TEST_MYSQL_URL", "mysql://u:p@localhost:3306/np_e2e_target"},
		{"mysql", "mysql://u:p@localhost/np_e2e_target", "NP_INTEGRATION_MYSQL_URL", "mysql://u:p@127.0.0.1:3306/np_e2e_target"},
		{"mysql", "mysql://u:p@LOCALHOST:3306/np_e2e_target?tls=false", "NP_RUNTIME_MYSQL_URL", "mysql://u:p@localhost.:3306/NP_E2E_TARGET"},
		{"mysql", "mysql://u:p@[::1]:3306/np_e2e_target", "NP_RUNTIME_MYSQL_EMPTY_URL", "mysql://u:p@localhost:3306/np_e2e_target"},
		{"postgres", "postgresql://u:p@127.0.0.1:5432/np_e2e_target", "NP_TEST_POSTGRES_URL", "postgres://u:p@localhost:5432/np_e2e_target"},
		{"postgres", "postgres://u:p@localhost/np_e2e_target", "NP_INTEGRATION_POSTGRES_URL", "postgresql://u:p@127.0.0.1:5432/np_e2e_target"},
		{"postgres", "postgres://u:p@localhost:5432/np_e2e_%74arget", "NP_RUNTIME_POSTGRES_URL", "postgres://u:p@LOCALHOST/np_e2e_target"},
		{"postgres", "postgres://u:p@[0:0:0:0:0:0:0:1]/np_e2e_target", "NP_RUNTIME_POSTGRES_EMPTY_URL", "postgresql://u:p@127.0.0.1:5432/np_e2e_target"},
	}
	for _, tc := range cases {
		cfg := isolationConfig(tc.engine, tc.target)
		environ := isolationEnvironForTest(map[string]string{tc.envKey: tc.envURL})
		err := validateE2eDatabaseIsolation(cfg, environ)
		if err == nil {
			t.Fatalf("%s conflict with %s was accepted", tc.engine, tc.envKey)
		}
		if !strings.Contains(err.Error(), "same") {
			t.Fatalf("unexpected error for %s/%s: %v", tc.engine, tc.envKey, err)
		}
		for _, secret := range []string{"secret", "u:p", tc.target, tc.envURL} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked sensitive value %q: %v", secret, err)
			}
		}
	}
}

func TestE2eIsolationRejectsRoundDuplicates(t *testing.T) {
	cfg := isolationConfig("mysql", "mysql://u:p@127.0.0.1:3306/np_e2e_target")
	environ := isolationEnvironForTest(map[string]string{
		"NP_E2E_MYSQL_URL_R1": "mysql://u:p@localhost/np_e2e_round",
		"NP_E2E_MYSQL_URL_R2": "mysql://u:p@127.0.0.1:3306/np_e2e_round",
	})
	err := validateE2eDatabaseIsolation(cfg, environ)
	if err == nil || !strings.Contains(err.Error(), "every E2E round must use an isolated database") {
		t.Fatalf("expected duplicate round rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "u:p") {
		t.Fatalf("round error leaked credentials: %v", err)
	}
}

func TestE2eIsolationCurrentRoundRules(t *testing.T) {
	cfg := isolationConfig("postgres", "postgresql://u:p@localhost:5432/np_e2e_target")
	// The current round may share the address that is explicitly selected.
	okEnv := isolationEnvironForTest(map[string]string{
		"NP_E2E_POSTGRES_URL_R1": "postgres://u:p@127.0.0.1/np_e2e_target",
		"NP_E2E_POSTGRES_URL_R2": "postgresql://u:p@127.0.0.1:5432/np_e2e_other",
		"NP_E2E_CURRENT_ROUND":   "1",
	})
	if err := validateE2eDatabaseIsolation(cfg, okEnv); err != nil {
		t.Fatalf("valid current round should pass: %v", err)
	}
	// Without CURRENT_ROUND a matching round URL is rejected as ambiguous.
	noCurrent := isolationEnvironForTest(map[string]string{
		"NP_E2E_POSTGRES_URL_R1": "postgres://u:p@127.0.0.1/np_e2e_target",
	})
	if err := validateE2eDatabaseIsolation(cfg, noCurrent); err == nil {
		t.Fatal("expected matching round URL without CURRENT_ROUND to be rejected")
	}
	// CURRENT_ROUND selecting another address must not match.
	wrongRound := isolationEnvironForTest(map[string]string{
		"NP_E2E_POSTGRES_URL_R2": "postgresql://u:p@127.0.0.1:5432/np_e2e_other",
		"NP_E2E_CURRENT_ROUND":   "1",
	})
	if err := validateE2eDatabaseIsolation(cfg, wrongRound); err == nil || !strings.Contains(err.Error(), "CURRENT_ROUND") {
		t.Fatalf("expected current-round mismatch rejection, got %v", err)
	}
	for _, value := range []string{"", "0", "-1", "1.5", "abc"} {
		bad := isolationEnvironForTest(map[string]string{
			"NP_E2E_POSTGRES_URL_R1": "postgresql://u:p@127.0.0.1:5432/np_e2e_target",
			"NP_E2E_CURRENT_ROUND":   value,
		})
		if err := validateE2eDatabaseIsolation(cfg, bad); err == nil {
			t.Fatalf("expected invalid CURRENT_ROUND %q to be rejected", value)
		}
	}
}

func TestE2eIsolationRejectsRoundConflictingWithCrossSuite(t *testing.T) {
	cfg := isolationConfig("mysql", "mysql://u:p@127.0.0.1:3306/np_e2e_target")
	environ := isolationEnvironForTest(map[string]string{
		"NP_E2E_MYSQL_URL_R1": "mysql://u:p@localhost/np_e2e_shared",
		"NP_TEST_MYSQL_URL":   "mysql://u:p@127.0.0.1:3306/np_e2e_shared",
	})
	err := validateE2eDatabaseIsolation(cfg, environ)
	if err == nil || !strings.Contains(err.Error(), "isolated from test/integration/runtime") {
		t.Fatalf("expected round/cross conflict rejection, got %v", err)
	}
}

func TestE2eIsolationErrorsDoNotLeakCredentials(t *testing.T) {
	cfg := isolationConfig("mysql", "mysql://leakuser:leakpass@127.0.0.1:3306/np_e2e_target")
	environ := isolationEnvironForTest(map[string]string{
		"NP_TEST_MYSQL_URL": "mysql://otheruser:otherpass@localhost:3306/np_e2e_target",
	})
	err := validateE2eDatabaseIsolation(cfg, environ)
	if err == nil {
		t.Fatal("expected conflict")
	}
	for _, secret := range []string{"leakuser", "leakpass", "otheruser", "otherpass", "mysql://"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked %q: %v", secret, err)
		}
	}
}

func TestPreflightRejectsIsolationConflictBeforeConnecting(t *testing.T) {
	t.Setenv("NP_E2E_CURRENT_ROUND", "1")
	t.Setenv("NP_E2E_MYSQL_URL_R1", "mysql://u:p@localhost:3306/np_e2e_probe_target")
	t.Setenv("NP_E2E_MYSQL_URL_R2", "mysql://u:p@127.0.0.1:3306/np_e2e_probe_other")
	t.Setenv("NP_TEST_MYSQL_URL", "mysql://u:p@127.0.0.1:3306/np_e2e_probe_target")
	cfg := isolationConfig("mysql", "mysql://u:p@127.0.0.1:3306/np_e2e_probe_target")
	_, err := runPreflight(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "same mysql database") {
		t.Fatalf("expected isolation rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "connect") || strings.Contains(err.Error(), "refused") {
		t.Fatalf("preflight appears to have attempted a connection: %v", err)
	}
}

func TestOpenTargetRejectsNonDisposableNameBeforeConnecting(t *testing.T) {
	cfg := isolationConfig("mysql", "mysql://u:p@127.0.0.1:1/production?tls=false")
	_, _, err := openTarget(cfg, true)
	if err == nil || !strings.Contains(err.Error(), "disposable") {
		t.Fatalf("expected disposable-name rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "connect") || strings.Contains(err.Error(), "refused") {
		t.Fatalf("openTarget appears to have attempted a connection: %v", err)
	}
}
