package connection

import (
	"strings"
	"testing"
)

// FuzzSplitRemotePath checks that any input splits without panicking, the leaf
// never carries a separator, and the pieces rejoin to the slash-normalized input.
func FuzzSplitRemotePath(f *testing.F) {
	for _, seed := range []string{
		`C:\hyperv\vhds\disk.vhdx`,
		`C:/hyperv/vhds/disk.vhdx`,
		`C:\mixed/separators\file.iso`,
		`disk.vhdx`,
		`C:\`,
		`\\server\share\file`,
		"",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, p string) {
		dir, name := splitRemotePath(p)
		if strings.ContainsAny(name, `/\`) {
			t.Fatalf("name %q contains a separator (input %q)", name, p)
		}
		norm := strings.ReplaceAll(p, `\`, "/")
		if !strings.Contains(norm, "/") {
			if dir != "." || name != norm {
				t.Fatalf("no separator: got (%q, %q) for %q", dir, name, p)
			}
			return
		}
		if dir+"/"+name != norm {
			t.Fatalf("rejoin %q != %q", dir+"/"+name, norm)
		}
	})
}
