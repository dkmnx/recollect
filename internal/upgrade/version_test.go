package upgrade

// audit: behavior - SemVer parsing, normalization, ordering, and tag rejection for release versions.
// audit: regression - a loose parser would accept a malformed tag and build a bad release URL.
// audit: coverage gap - no other package parsed release tags or compared prerelease precedence.
// audit: seam - the exported Version, ParseTag, and Compare helpers, with no network or filesystem.

import "testing"

func TestParseTagAcceptsReleaseTags(t *testing.T) {
	cases := map[string]string{
		"v1.2.3":                               "v1.2.3",
		"1.2.3":                                "v1.2.3",
		"v1.0.0-alpha.1":                       "v1.0.0-alpha.1",
		"v1.0.0+build.5":                       "v1.0.0+build.5",
		"v1.0.0-rc.1+sha.abc123":               "v1.0.0-rc.1+sha.abc123",
		"v0.4.1-0.20261223000000-abcdef123456": "v0.4.1-0.20261223000000-abcdef123456",
	}
	for input, want := range cases {
		parsed, err := ParseTag(input)
		if err != nil {
			t.Fatalf("ParseTag(%q) = %v", input, err)
		}
		if got := parsed.String(); got != want {
			t.Fatalf("ParseTag(%q).String() = %q, want %q", input, got, want)
		}
	}
}

func TestParseTagRejectsInvalidTags(t *testing.T) {
	for _, input := range []string{
		"",
		"v",
		"1",
		"1.2",
		"1.2.3.4",
		"v1.2.3/",
		"v1.2.3?download=1",
		"v1.2.3 x",
		" v1.2.3",
		"v1.2.3 ",
		"v1.02.3",
		"v1.2.3-",
		"v1.2.3-01",
		"v1.2.3+",
		"v1.2.3-a..b",
		"V1.2.3",
		"-1.2.3",
		"v1.2.3\n",
		"devel",
		"v99999999999999999999.0.0",
	} {
		if _, err := ParseTag(input); err == nil {
			t.Fatalf("ParseTag(%q) accepted an invalid tag", input)
		}
	}
}

func TestCompareSemVerPrecedence(t *testing.T) {
	ordered := []string{
		"v1.0.0-alpha",
		"v1.0.0-alpha.1",
		"v1.0.0-alpha.beta",
		"v1.0.0-beta",
		"v1.0.0-beta.2",
		"v1.0.0-beta.11",
		"v1.0.0-rc.1",
		"v1.0.0",
		"v1.0.1",
		"v1.1.0",
		"v2.0.0",
	}
	for i := 0; i+1 < len(ordered); i++ {
		a := mustParse(t, ordered[i])
		b := mustParse(t, ordered[i+1])
		if got := Compare(a, b); got != -1 {
			t.Fatalf("Compare(%s, %s) = %d, want -1", ordered[i], ordered[i+1], got)
		}
		if got := Compare(b, a); got != 1 {
			t.Fatalf("Compare(%s, %s) = %d, want 1", ordered[i+1], ordered[i], got)
		}
	}
}

func TestCompareIgnoresBuildMetadata(t *testing.T) {
	a := mustParse(t, "v1.2.3+one")
	b := mustParse(t, "v1.2.3+two")
	if got := Compare(a, b); got != 0 {
		t.Fatalf("Compare with build metadata = %d, want 0", got)
	}
}

func TestComparePseudoVersion(t *testing.T) {
	pseudo := mustParse(t, "v0.4.1-0.20261223000000-abcdef123456")
	release := mustParse(t, "v0.4.1")
	next := mustParse(t, "v0.5.0")
	if got := Compare(pseudo, release); got != -1 {
		t.Fatalf("pseudo vs release = %d, want -1", got)
	}
	if got := Compare(next, pseudo); got != 1 {
		t.Fatalf("next vs pseudo = %d, want 1", got)
	}
}

func TestFileVersionStripsTagPrefix(t *testing.T) {
	version := mustParse(t, "v0.5.0")
	if got := version.FileVersion(); got != "0.5.0" {
		t.Fatalf("FileVersion = %q", got)
	}
	version = mustParse(t, "v0.5.0-rc.1+meta")
	if got := version.FileVersion(); got != "0.5.0-rc.1+meta" {
		t.Fatalf("FileVersion = %q", got)
	}
}

func mustParse(t *testing.T, text string) Version {
	t.Helper()
	version, err := ParseTag(text)
	if err != nil {
		t.Fatalf("ParseTag(%q): %v", text, err)
	}
	return version
}
