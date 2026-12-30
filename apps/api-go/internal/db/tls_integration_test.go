package db_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestTLSVerificationIntegration requires real MySQL/PostgreSQL servers
// configured with TLS:
//
//	GOOD      verifies the private CA and hostname (SAN) and proves the real
//	          session is encrypted with a cipher (not merely that Ping works).
//	BAD_CA    reaches the same TLS server but trusts a different, untrusted CA.
//	BAD_HOST  reaches the same TLS server with the trusted CA but a hostname
//	          that is not present in the server certificate SAN.
//	PLAIN     points at a separate instance that does not offer TLS at all.
//
// The 8 variables are NP_TLS_{MYSQL,POSTGRES}_{GOOD,BAD_CA,BAD_HOST,PLAIN}_URL.
// When NP_REQUIRE_TLS_INTEGRATION=1 every variable is mandatory; otherwise a
// missing fixture is reported as a visible Skip. Negative cases must reach the
// TLS handshake (opening a valid URL must not fail during configuration), fail
// at Ping, and map to the expected safe category; configuration/open failures
// are never counted as negative TLS successes.
func TestTLSVerificationIntegration(t *testing.T) {
	cases := []struct {
		name     string
		engine   db.Engine
		good     string
		badCA    string
		badHost  string
		plain    string
	}{
		{
			name: "mysql", engine: db.EngineMySQL,
			good: "NP_TLS_MYSQL_GOOD_URL", badCA: "NP_TLS_MYSQL_BAD_CA_URL",
			badHost: "NP_TLS_MYSQL_BAD_HOST_URL", plain: "NP_TLS_MYSQL_PLAIN_URL",
		},
		{
			name: "postgres", engine: db.EnginePostgres,
			good: "NP_TLS_POSTGRES_GOOD_URL", badCA: "NP_TLS_POSTGRES_BAD_CA_URL",
			badHost: "NP_TLS_POSTGRES_BAD_HOST_URL", plain: "NP_TLS_POSTGRES_PLAIN_URL",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			required := []string{tc.good, tc.badCA, tc.badHost, tc.plain}
			missing := make([]string, 0, len(required))
			for _, env := range required {
				if strings.TrimSpace(os.Getenv(env)) == "" {
					missing = append(missing, env)
				}
			}
			if len(missing) > 0 {
				if os.Getenv("NP_REQUIRE_TLS_INTEGRATION") == "1" {
					t.Fatalf("NP_REQUIRE_TLS_INTEGRATION=1 requires all TLS fixtures; missing: %s", strings.Join(missing, ", "))
				}
				t.Skipf("TLS integration fixtures not configured (visible skip; missing: %s)", strings.Join(missing, ", "))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			goodURL := strings.TrimSpace(os.Getenv(tc.good))
			goodPassword := tlsURLPassword(t, goodURL)
			if goodPassword == "" {
				t.Fatalf("GOOD fixture URL must contain a synthetic password")
			}
			handle, engine, err := db.OpenDatabaseWithEngine(goodURL)
			if err != nil {
				t.Fatalf("GOOD TLS URL open failed: %v", db.SafeDatabaseError(tc.engine, "open", err))
			}
			defer func() {
				if closeErr := handle.Close(); closeErr != nil {
					t.Errorf("close GOOD TLS database: %v", closeErr)
				}
			}()
			if engine != tc.engine {
				t.Fatalf("GOOD engine = %q, want %q", engine, tc.engine)
			}
			if err := handle.PingContext(ctx); err != nil {
				t.Fatalf("GOOD TLS connect failed: %v", db.SafeDatabaseError(tc.engine, "connect", err))
			}
			good := inspectEncryptedSession(t, ctx, handle, tc.engine)
			if good.serverVersion == "" || good.currentUser == "" || good.cipher == "" {
				t.Fatalf("GOOD session is missing server identity/encryption details: %+v", good)
			}
			t.Logf("GOOD %s connected with verified TLS: server=%q user=%q cipher=%q tables=%d", tc.name, good.serverVersion, good.currentUser, good.cipher, good.tables)

			negativeCases := []struct {
				name         string
				env          string
				wantCategory string
				verifyKind   string
			}{
				{name: "BAD_CA", env: tc.badCA, wantCategory: "TLS verification failed", verifyKind: "trust"},
				{name: "BAD_HOST", env: tc.badHost, wantCategory: "TLS verification failed", verifyKind: "hostname"},
				{name: "PLAIN", env: tc.plain, wantCategory: "TLS negotiation failed", verifyKind: "negotiation"},
			}
			for _, negative := range negativeCases {
				rawURL := strings.TrimSpace(os.Getenv(negative.env))
				password := tlsURLPassword(t, rawURL)
				caPaths := tlsURLCAPaths(t, rawURL)
				if password == "" {
					t.Fatalf("%s fixture URL must contain a synthetic password", negative.name)
				}

				badHandle, gotEngine, openErr := db.OpenDatabaseWithEngine(rawURL)
				if openErr != nil {
					if badHandle != nil {
						_ = badHandle.Close()
					}
					// A parse/open failure means the fixture URL itself is wrong
					// (e.g. missing CA file) and must not count as a TLS negative.
					t.Fatalf("%s was rejected before connecting (%v); a TLS negative case must reach the handshake and fail there",
						negative.name, db.SafeDatabaseError(tc.engine, "open", openErr))
				}
				if gotEngine != tc.engine {
					_ = badHandle.Close()
					t.Fatalf("%s engine = %q, want %q", negative.name, gotEngine, tc.engine)
				}
				pingErr := badHandle.PingContext(ctx)
				_ = badHandle.Close()
				if pingErr == nil {
					t.Fatalf("%s unexpectedly established a connection", negative.name)
				}
				safe := db.SafeDatabaseError(tc.engine, "connect", pingErr).Error()
				assertTLSNegativeRedaction(t, negative.name, rawURL, password, caPaths, pingErr.Error(), safe)
				if !strings.Contains(safe, negative.wantCategory) {
					t.Fatalf("%s safe classification = %q, want category %q", negative.name, safe, negative.wantCategory)
				}
				for _, unrelated := range []string{"connection failed", "connection timed out", "authentication failed", "invalid database configuration", "permission denied", "source database not found"} {
					if strings.Contains(safe, unrelated) {
						t.Fatalf("%s was misclassified as %q: %q", negative.name, unrelated, safe)
					}
				}
				rawText := strings.ToLower(pingErr.Error())
				switch negative.verifyKind {
				case "trust":
					if !strings.Contains(rawText, "x509") && !strings.Contains(rawText, "certificate") && !strings.Contains(rawText, "tls") {
						t.Fatalf("%s failure is not a certificate verification error (safe classification=%q)", negative.name, safe)
					}
				case "hostname":
					if !strings.Contains(rawText, "x509") && !strings.Contains(rawText, "certificate") && !strings.Contains(rawText, "hostname") {
						t.Fatalf("%s failure is not a certificate/hostname verification error (safe classification=%q)", negative.name, safe)
					}
				case "negotiation":
					if !strings.Contains(rawText, "tls") && !strings.Contains(rawText, "ssl") {
						t.Fatalf("%s failure does not mention TLS/SSL negotiation (safe classification=%q)", negative.name, safe)
					}
				}
				t.Logf("%s %s rejected at TLS layer: %s", tc.name, negative.name, safe)
			}

			if err := handle.PingContext(ctx); err != nil {
				t.Fatalf("GOOD connection stopped working after negative attempts: %v", db.SafeDatabaseError(tc.engine, "connect", err))
			}
			after := inspectEncryptedSession(t, ctx, handle, tc.engine)
			if after.tables != good.tables {
				t.Fatalf("target structure changed during negative TLS attempts: tables %d -> %d", good.tables, after.tables)
			}
			if after.cipher == "" {
				t.Fatal("GOOD session lost TLS encryption after negative attempts")
			}
		})
	}
}

type encryptedSession struct {
	serverVersion string
	currentUser   string
	cipher        string
	tables        int
}

func inspectEncryptedSession(t *testing.T, ctx context.Context, handle *sql.DB, engine db.Engine) encryptedSession {
	t.Helper()
	var info encryptedSession
	switch engine {
	case db.EngineMySQL:
		var name, cipher string
		if err := handle.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &cipher); err != nil {
			t.Fatalf("read mysql TLS cipher: %v", db.SafeDatabaseError(engine, "session", err))
		}
		if cipher == "" {
			t.Fatalf("mysql session is not encrypted (Ssl_cipher empty)")
		}
		info.cipher = cipher
		if err := handle.QueryRowContext(ctx, "SELECT VERSION(), CURRENT_USER()").Scan(&info.serverVersion, &info.currentUser); err != nil {
			t.Fatalf("read mysql session identity: %v", db.SafeDatabaseError(engine, "session", err))
		}
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()").Scan(&info.tables); err != nil {
			t.Fatalf("read mysql table count: %v", db.SafeDatabaseError(engine, "session", err))
		}
	case db.EnginePostgres:
		var ssl bool
		var version, cipher sql.NullString
		if err := handle.QueryRowContext(ctx,
			"SELECT ssl, version, cipher FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&ssl, &version, &cipher); err != nil {
			t.Fatalf("read postgres TLS state: %v", db.SafeDatabaseError(engine, "session", err))
		}
		if !ssl || !cipher.Valid || cipher.String == "" {
			t.Fatalf("postgres session is not encrypted (ssl=%v cipher=%q)", ssl, cipher.String)
		}
		info.cipher = cipher.String
		if err := handle.QueryRowContext(ctx, "SELECT version(), current_user").Scan(&info.serverVersion, &info.currentUser); err != nil {
			t.Fatalf("read postgres session identity: %v", db.SafeDatabaseError(engine, "session", err))
		}
		if err := handle.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public'").Scan(&info.tables); err != nil {
			t.Fatalf("read postgres table count: %v", db.SafeDatabaseError(engine, "session", err))
		}
	default:
		t.Fatalf("unexpected engine %q for TLS integration session check", engine)
	}
	return info
}

func tlsURLPassword(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return ""
	}
	password, _ := u.User.Password()
	return password
}

func tlsURLCAPaths(t *testing.T, rawURL string) []string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	query := u.Query()
	paths := make([]string, 0, 2)
	for _, key := range []string{"ssl-ca", "sslrootcert"} {
		if value := strings.TrimSpace(query.Get(key)); value != "" && value != "system" {
			paths = append(paths, value)
		}
	}
	return paths
}

// assertTLSNegativeRedaction checks that neither the driver error nor the safe
// category exposes the synthetic password, the username, CA file paths or the
// raw URL. Failure messages never print the raw URL/error body.
func assertTLSNegativeRedaction(t *testing.T, caseName, rawURL, password string, caPaths []string, driverErr, safe string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		t.Fatalf("%s fixture URL is not a valid credential URL", caseName)
	}
	username := u.User.Username()
	// The raw driver error may name the login role/database (pgx prefixes
	// `failed to connect to user=... database=...`); the secret that must never
	// appear there is the password. The safe classification must not expose
	// the username either.
	if password != "" && strings.Contains(driverErr, password) {
		t.Fatalf("%s driver error leaked credentials", caseName)
	}
	if password != "" && strings.Contains(driverErr, url.QueryEscape(password)) {
		t.Fatalf("%s driver error leaked encoded credentials", caseName)
	}
	for _, secret := range []string{password, username} {
		if secret == "" {
			continue
		}
		if strings.Contains(safe, secret) {
			t.Fatalf("%s safe error leaked credentials", caseName)
		}
	}
	for _, path := range caPaths {
		if strings.Contains(safe, path) {
			t.Fatalf("%s safe error leaked a CA file path", caseName)
		}
	}
	if strings.Contains(safe, "://") || strings.Contains(safe, "password") {
		t.Fatalf("%s safe error contains URL material (classification=%q)", caseName, safe)
	}
}
