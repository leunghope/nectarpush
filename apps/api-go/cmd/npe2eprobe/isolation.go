package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Same-database isolation for the independent E2E database probe. The launcher
// and global-setup enforce this in JavaScript before Playwright starts; the Go
// probe re-verifies it before opening any connection so a directly invoked
// probe can never touch a database shared with NP_TEST / NP_INTEGRATION /
// NP_RUNTIME or with another E2E round. Error messages name variables only and
// never include URLs, credentials or database names.

var crossDatabaseEnvKeys = map[string][]string{
	"mysql": {
		"NP_TEST_MYSQL_URL",
		"NP_INTEGRATION_MYSQL_URL",
		"NP_RUNTIME_MYSQL_URL",
		"NP_RUNTIME_MYSQL_EMPTY_URL",
	},
	"postgres": {
		"NP_TEST_POSTGRES_URL",
		"NP_INTEGRATION_POSTGRES_URL",
		"NP_RUNTIME_POSTGRES_URL",
		"NP_RUNTIME_POSTGRES_EMPTY_URL",
	},
}

var e2eRoundURLPattern = regexp.MustCompile(`^NP_E2E_(MYSQL|POSTGRES)_URL_R([1-9][0-9]*)$`)
var positiveRoundPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

type databaseIdentity struct {
	engine       string
	host         string
	port         string
	databaseName string
}

func (identity databaseIdentity) key() string {
	return identity.engine + "|" + identity.host + "|" + identity.port + "|" + identity.databaseName
}

func envToMap(environ []string) map[string]string {
	result := make(map[string]string, len(environ))
	for _, entry := range environ {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		result[key] = value
	}
	return result
}

func normalizeIdentityHost(hostname, label string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(hostname))
	host = strings.Trim(host, "[]")
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return "", fmt.Errorf("%s has no hostname for same-database isolation checking", label)
	}
	switch host {
	case "localhost", "127.0.0.1", "::1", "0:0:0:0:0:0:0:1":
		return "127.0.0.1", nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	return host, nil
}

func engineForProtocol(protocol string) string {
	switch protocol {
	case "mysql:":
		return "mysql"
	case "postgres:", "postgresql:":
		return "postgres"
	default:
		return ""
	}
}

func defaultPortForEngine(engine string) string {
	if engine == "mysql" {
		return "3306"
	}
	return "5432"
}

func parseDatabaseIdentity(rawURL, expectedEngine, label string) (databaseIdentity, error) {
	text := strings.TrimSpace(rawURL)
	if text == "" {
		return databaseIdentity{}, fmt.Errorf("%s is blank; cannot verify E2E database isolation", label)
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return databaseIdentity{}, fmt.Errorf("%s is not a valid URL; refusing to continue without same-database isolation verification", label)
	}
	schemeEngine := engineForProtocol(parsed.Scheme + ":")
	if schemeEngine == "" || schemeEngine != expectedEngine {
		return databaseIdentity{}, fmt.Errorf("%s does not use the expected %s URL protocol; refusing to continue without same-database isolation verification", label, expectedEngine)
	}
	hostname := parsed.Hostname()
	if hostname == "" {
		return databaseIdentity{}, fmt.Errorf("%s has no explicit hostname for same-database isolation checking", label)
	}
	port := parsed.Port()
	if port == "" {
		port = defaultPortForEngine(expectedEngine)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return databaseIdentity{}, fmt.Errorf("%s has an invalid port for same-database isolation checking", label)
	}
	rawDatabase := strings.TrimRight(strings.TrimLeft(parsed.Path, "/"), "/")
	if rawDatabase == "" || strings.Contains(rawDatabase, "/") {
		return databaseIdentity{}, fmt.Errorf("%s has no usable database name for same-database isolation checking", label)
	}
	// url.Parse already percent-decodes Path; PathUnescape is a defensive check
	// for encoded separators and invalid escapes.
	databaseName, err := url.PathUnescape(rawDatabase)
	if err != nil || databaseName == "" || strings.Contains(databaseName, "/") {
		return databaseIdentity{}, fmt.Errorf("%s has an invalid database name encoding for same-database isolation checking", label)
	}
	host, err := normalizeIdentityHost(hostname, label)
	if err != nil {
		return databaseIdentity{}, err
	}
	return databaseIdentity{
		engine:       expectedEngine,
		host:         host,
		port:         strconv.Itoa(portNumber),
		databaseName: strings.ToLower(strings.TrimSpace(databaseName)),
	}, nil
}

type roundTarget struct {
	key      string
	identity databaseIdentity
}

func collectRoundTargets(env map[string]string, engine string) ([]roundTarget, error) {
	keys := make([]string, 0)
	for key := range env {
		match := e2eRoundURLPattern.FindStringSubmatch(key)
		if match == nil || strings.ToLower(match[1]) != engine {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	targets := make([]roundTarget, 0, len(keys))
	for _, key := range keys {
		raw := env[key]
		if strings.TrimSpace(raw) == "" {
			continue
		}
		identity, err := parseDatabaseIdentity(raw, engine, key)
		if err != nil {
			return nil, err
		}
		targets = append(targets, roundTarget{key: key, identity: identity})
	}
	return targets, nil
}

func readCurrentRound(env map[string]string) (string, bool, error) {
	raw, exists := env["NP_E2E_CURRENT_ROUND"]
	if !exists {
		return "", false, nil
	}
	text := strings.TrimSpace(raw)
	if !positiveRoundPattern.MatchString(text) {
		return "", false, errors.New("NP_E2E_CURRENT_ROUND must be a positive integer when set; refusing ambiguous E2E round database selection")
	}
	return text, true, nil
}

func validateE2eDatabaseIsolation(cfg config, environ []string) error {
	if cfg.expect != "mysql" && cfg.expect != "postgres" {
		return nil
	}
	env := envToMap(environ)
	target, err := parseDatabaseIdentity(cfg.databaseURL, cfg.expect, "NP_E2E_DATABASE_URL")
	if err != nil {
		return err
	}
	currentRound, hasCurrentRound, err := readCurrentRound(env)
	if err != nil {
		return err
	}
	if hasCurrentRound {
		currentKey := "NP_E2E_" + strings.ToUpper(cfg.expect) + "_URL_R" + currentRound
		currentRaw, exists := env[currentKey]
		if !exists || strings.TrimSpace(currentRaw) == "" {
			return fmt.Errorf("NP_E2E_CURRENT_ROUND=%s is set but %s is missing or blank; refusing E2E database selection", currentRound, currentKey)
		}
		currentIdentity, identityErr := parseDatabaseIdentity(currentRaw, cfg.expect, currentKey)
		if identityErr != nil {
			return identityErr
		}
		if currentIdentity.key() != target.key() {
			return fmt.Errorf("NP_E2E_CURRENT_ROUND=%s requires NP_E2E_DATABASE_URL to match %s after normalization; refusing mismatched E2E round database", currentRound, currentKey)
		}
	}
	for _, crossKey := range crossDatabaseEnvKeys[cfg.expect] {
		raw, exists := env[crossKey]
		if !exists || strings.TrimSpace(raw) == "" {
			continue
		}
		crossIdentity, identityErr := parseDatabaseIdentity(raw, cfg.expect, crossKey)
		if identityErr != nil {
			return identityErr
		}
		if crossIdentity.key() == target.key() {
			return fmt.Errorf("NP_E2E_DATABASE_URL resolves to the same %s database as %s after normalization; E2E databases must be isolated from test/integration/runtime databases", cfg.expect, crossKey)
		}
	}
	roundTargets, err := collectRoundTargets(env, cfg.expect)
	if err != nil {
		return err
	}
	seen := make(map[string]string)
	for _, round := range roundTargets {
		if previousKey, duplicate := seen[round.identity.key()]; duplicate {
			return fmt.Errorf("%s and %s resolve to the same %s database after normalization; every E2E round must use an isolated database", previousKey, round.key, cfg.expect)
		}
		seen[round.identity.key()] = round.key
		if round.identity.key() == target.key() {
			allowed := hasCurrentRound && round.key == "NP_E2E_"+strings.ToUpper(cfg.expect)+"_URL_R"+currentRound
			if !allowed {
				return fmt.Errorf("NP_E2E_DATABASE_URL resolves to the same %s database as %s after normalization; each E2E round must use an isolated database", cfg.expect, round.key)
			}
		}
		for _, crossKey := range crossDatabaseEnvKeys[cfg.expect] {
			raw, exists := env[crossKey]
			if !exists || strings.TrimSpace(raw) == "" {
				continue
			}
			crossIdentity, identityErr := parseDatabaseIdentity(raw, cfg.expect, crossKey)
			if identityErr != nil {
				return identityErr
			}
			if crossIdentity.key() == round.identity.key() {
				return fmt.Errorf("%s resolves to the same %s database as %s after normalization; every E2E round must be isolated from test/integration/runtime databases", round.key, cfg.expect, crossKey)
			}
		}
	}
	return nil
}

func isolationEnvironForTest(entries map[string]string) []string {
	environ := make([]string, 0, len(entries)+1)
	for key, value := range entries {
		environ = append(environ, key+"="+value)
	}
	return environ
}
