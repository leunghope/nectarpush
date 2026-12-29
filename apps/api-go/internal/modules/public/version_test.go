package public

import "testing"

// TestResolveVersion pins currentVersion() from
// apps/api/src/common/app-version.ts:
//
//	raw = APP_VERSION || npm_package_version || '0.2.0'
//	return raw.trim().replace(/^v/i, '') || '0.2.0'
func TestResolveVersion(t *testing.T) {
	cases := []struct {
		name       string
		appVersion string
		npmVersion string
		fallback   string
		want       string
	}{
		{
			name: "nothing set reports the build default",
			want: "0.2.0",
		},
		{
			name:     "empty fallback still reports 0.2.0",
			fallback: "",
			want:     "0.2.0",
		},
		{
			name:       "APP_VERSION wins",
			appVersion: "1.2.3",
			npmVersion: "9.9.9",
			fallback:   "0.2.0",
			want:       "1.2.3",
		},
		{
			name:       "npm_package_version is the second choice",
			npmVersion: "0.2.1",
			fallback:   "0.2.0",
			want:       "0.2.1",
		},
		{
			name:     "fallback is only consulted when both variables are unset",
			fallback: "0.3.0",
			want:     "0.3.0",
		},
		{
			name:       "one leading lowercase v is stripped",
			appVersion: "v1.2.3",
			want:       "1.2.3",
		},
		{
			name:       "one leading uppercase V is stripped",
			appVersion: "V1.2.3",
			want:       "1.2.3",
		},
		{
			name:       "surrounding whitespace is trimmed before the prefix strip",
			appVersion: "  V2.0-beta.1  ",
			want:       "2.0-beta.1",
		},
		{
			name:       "only one v is stripped, like the non-global regexp",
			appVersion: "vv1.0.0",
			want:       "v1.0.0",
		},
		{
			name:       "a bare v trims down to the literal default",
			appVersion: "v",
			want:       "0.2.0",
		},
		{
			name:       "whitespace-only APP_VERSION wins over npm and then defaults",
			appVersion: "   ",
			npmVersion: "9.9.9",
			fallback:   "0.2.0",
			want:       "0.2.0",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ResolveVersion(testCase.appVersion, testCase.npmVersion, testCase.fallback)
			if got != testCase.want {
				t.Errorf("ResolveVersion(%q, %q, %q) = %q, want %q",
					testCase.appVersion, testCase.npmVersion, testCase.fallback, got, testCase.want)
			}
		})
	}
}

// TestResolveCommit pins currentCommit(): `GIT_COMMIT || null`, with nil
// marshalling to JSON null.
func TestResolveCommit(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		fallback string
		want     *string
	}{
		{name: "absent is null", want: nil},
		{name: "empty fallback is null too", fallback: "", want: nil},
		{name: "environment value is emitted verbatim", env: "abc1234", want: strPtr("abc1234")},
		{name: "fallback is used when the environment is empty", fallback: "def5678", want: strPtr("def5678")},
		{name: "environment wins over the fallback", env: "abc1234", fallback: "def5678", want: strPtr("abc1234")},
		{name: "whitespace is not trimmed (Node keeps it)", env: " ", want: strPtr(" ")},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ResolveCommit(testCase.env, testCase.fallback)
			switch {
			case testCase.want == nil && got == nil:
			case testCase.want == nil || got == nil:
				t.Errorf("ResolveCommit(%q, %q) = %v, want %v", testCase.env, testCase.fallback, got, testCase.want)
			case *got != *testCase.want:
				t.Errorf("ResolveCommit(%q, %q) = %q, want %q", testCase.env, testCase.fallback, *got, *testCase.want)
			}
		})
	}
}

func strPtr(value string) *string { return &value }
