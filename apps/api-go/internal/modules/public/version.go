package public

import "strings"

// defaultVersion is the literal at the end of the Node fallback chain
// (apps/api/src/common/app-version.ts).
const defaultVersion = "0.2.0"

// ResolveVersion reproduces currentVersion() from
// apps/api/src/common/app-version.ts:
//
//	raw = process.env.APP_VERSION || process.env.npm_package_version || '0.2.0'
//	return raw.trim().replace(/^v/i, '') || '0.2.0'
//
// fallback is the version injected into the binary at build time. It is
// consulted only when both environment variables are empty.
//
// Only ONE leading "v"/"V" is stripped (the regexp is anchored but not global),
// and a value that trims down to nothing falls back to 0.2.0 rather than to the
// npm version — Node picks the variable before trimming.
func ResolveVersion(appVersion, npmVersion, fallback string) string {
	raw := appVersion
	if raw == "" {
		raw = npmVersion
	}
	if raw == "" {
		raw = fallback
	}
	normalized := strings.TrimSpace(raw)
	if len(normalized) > 0 && (normalized[0] == 'v' || normalized[0] == 'V') {
		normalized = normalized[1:]
	}
	if normalized == "" {
		return defaultVersion
	}
	return normalized
}

// ResolveCommit reproduces currentCommit(): `process.env.GIT_COMMIT || null`.
//
// A nil result marshals as JSON null, which is what Node sends when the
// variable is absent — do not substitute "" (the SPA shows the commit chip only
// when it is a non-null string). fallback is the Go injection point
// (Config.Commit, itself os.Getenv("GIT_COMMIT") in cmd/np/main.go); it keeps
// the handler testable. The value is not trimmed: Node does not trim either.
func ResolveCommit(envCommit, fallback string) *string {
	value := envCommit
	if value == "" {
		value = fallback
	}
	if value == "" {
		return nil
	}
	return &value
}
