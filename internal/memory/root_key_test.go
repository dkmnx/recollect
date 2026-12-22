package memory

// audit: behavior a root key cleans separators but keeps a filesystem root
// and an empty root intact.
// audit: regression trimming trailing separators turned "/" into ".", so a
// filesystem root resolved to the working directory.
// audit: coverage gap no test covered resolveRoot on root or empty paths.
// audit: seam none; the test calls resolveRoot directly.

import (
	"runtime"
	"testing"
)

func TestResolveRootKeepsFilesystemRoots(t *testing.T) {
	if got := resolveRoot(""); got != "" {
		t.Fatalf("resolveRoot(\"\") = %q, want empty", got)
	}
	if runtime.GOOS == "windows" {
		if got := resolveRoot(`C:\`); got != `C:\` {
			t.Fatalf("resolveRoot(C:\\) = %q, want the volume root", got)
		}
		if got := resolveRoot(`C:\work\app\`); got != `C:\work\app` {
			t.Fatalf("resolveRoot = %q, want the cleaned path", got)
		}
		return
	}
	if got := resolveRoot("/"); got != "/" {
		t.Fatalf("resolveRoot(/) = %q, want the filesystem root", got)
	}
	if got := resolveRoot("/work/app/"); got != "/work/app" {
		t.Fatalf("resolveRoot = %q, want the cleaned path", got)
	}
}
