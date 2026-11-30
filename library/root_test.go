package library

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRootConfinement(t *testing.T) {
	dir := t.TempDir()
	lib, outside := filepath.Join(dir, "lib"), filepath.Join(dir, "outside")
	os.MkdirAll(filepath.Join(lib, "a"), 0o755)
	os.MkdirAll(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "secret.flac"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(lib, "a", "in.flac"), []byte("y"), 0o644)
	os.Symlink(outside, filepath.Join(lib, "out"))
	os.Symlink(filepath.Join(outside, "secret.flac"), filepath.Join(lib, "a", "link.flac"))
	os.Symlink("in.flac", filepath.Join(lib, "a", "inside.flac"))
	r, err := openRoot(lib)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../outside/secret.flac", "out/secret.flac", "a/link.flac", "/etc/passwd",
		"a/../../outside/secret.flac", "", "a/\x00"} {
		if f, err := r.Open(rel, unix.O_RDONLY, 0); err == nil {
			f.Close()
			t.Errorf("opened %q", rel)
		}
	}
	// Symlinks are refused even inside the library, as the scanner ignores them.
	if f, err := r.Open("a/inside.flac", unix.O_RDONLY, 0); err == nil {
		f.Close()
		t.Error("followed a symlink")
	}
	if _, err := r.Create("out/new.flac"); err == nil {
		t.Error("created through a symlink out of the library")
	}
	if err := r.Rename("a/in.flac", "out/moved.flac", true); err == nil {
		t.Error("renamed out of the library")
	}
	if err := r.Rename("a/in.flac", "b/c/moved.flac", true); err != nil {
		t.Errorf("rename with new parents: %v", err)
	}
	f, _ := r.Create("x.flac")
	f.Close()
	if err := r.Rename("b/c/moved.flac", "x.flac", true); !errors.Is(err, unix.EEXIST) {
		t.Errorf("noReplace overwrote: %v", err)
	}
	if !r.Exists("x.flac") || r.Exists("nope.flac") {
		t.Error("Exists")
	}
	if _, err := os.Stat(filepath.Join(outside, "moved.flac")); err == nil {
		t.Error("file escaped")
	}
}

func TestFitComponents(t *testing.T) {
	long := ""
	for i := 0; i < 100; i++ {
		long += "é́"
	}
	got := fitComponents("a/" + long + "/" + long + ".flac")
	for _, c := range strings.Split(got, "/") {
		if len(c) > 255 {
			t.Fatal("component too long")
		}
	}
	if filepath.Ext(got) != ".flac" {
		t.Fatalf("extension lost: %s", got)
	}
}

// Network and FUSE filesystems often reject renameat2's flags.
func TestRenameWithoutRenameat2Flags(t *testing.T) {
	defer func(f func(int, string, int, string, uint) error) { renameat2 = f }(renameat2)
	renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	dir := t.TempDir()
	for _, n := range []string{"a.flac", "b.flac"} {
		os.WriteFile(filepath.Join(dir, n), []byte(n), 0o644)
	}
	r, err := openRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Rename("a.flac", "b.flac", true); !errors.Is(err, unix.EEXIST) {
		t.Fatalf("noReplace onto an existing file: %v", err)
	}
	if err := r.Rename("a.flac", "sub/c.flac", true); err != nil {
		t.Fatalf("noReplace onto a free name: %v", err)
	}
	if err := r.Rename("sub/c.flac", "b.flac", false); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "b.flac")); string(b) != "a.flac" {
		t.Fatalf("b.flac holds %q", b)
	}
}

func TestProbeFS(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "Artist/Album"), 0o755)
	lines, err := ProbeFS(dir, "Artist/Album")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		t.Log(l)
		if !strings.HasPrefix(l, "ok") && !strings.HasPrefix(l, "info") && !strings.Contains(l, "xattr") { // tmpfs may lack user xattrs
			t.Errorf("on a local disk: %s", l)
		}
	}
	left, _ := os.ReadDir(filepath.Join(dir, "Artist/Album"))
	incoming, _ := os.ReadDir(filepath.Join(dir, ".flactastic/incoming"))
	if len(left)+len(incoming) != 0 {
		t.Errorf("left behind: %v %v", left, incoming)
	}
}

func TestReplace(t *testing.T) {
	for _, network := range []bool{false, true} {
		dir := t.TempDir()
		r, err := openRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		r.network = network
		os.MkdirAll(filepath.Join(dir, "al"), 0o755)
		write := func(n, v string) { os.WriteFile(filepath.Join(dir, n), []byte(v), 0o644) }
		read := func(n string) string { b, _ := os.ReadFile(filepath.Join(dir, n)); return string(b) }
		write("al/t.flac", "old")
		write("al/.new", "new")
		open, _ := os.Open(filepath.Join(dir, "al/t.flac")) // a stream holding the original
		if err := r.Replace("al/.new", "al/t.flac"); err != nil {
			t.Fatalf("network=%v: %v", network, err)
		}
		if b, _ := io.ReadAll(open); string(b) != "old" {
			t.Errorf("network=%v: the open reader saw %q", network, b)
		}
		open.Close()
		if got := read("al/t.flac"); got != "new" {
			t.Errorf("network=%v: t.flac holds %q", network, got)
		}
		if left, _ := os.ReadDir(filepath.Join(dir, "al")); len(left) != 1 {
			t.Errorf("network=%v: left behind %v", network, left)
		}
		// Nothing to replace: the new file just moves in.
		write("al/.new2", "fresh")
		if err := r.Replace("al/.new2", "al/u.flac"); err != nil || read("al/u.flac") != "fresh" {
			t.Errorf("network=%v: into a free name: %v", network, err)
		}
		// The new file can't move in: the original must come back.
		if network {
			if err := r.Replace("al/missing", "al/t.flac"); err == nil {
				t.Error("replace from a missing file succeeded")
			}
			if read("al/t.flac") != "new" {
				t.Error("the original wasn't put back")
			}
			if left, _ := os.ReadDir(filepath.Join(dir, "al")); len(left) != 2 {
				t.Errorf("left behind %v", left)
			}
		}
	}
}

// lock gives each of dirs, beneath root, the mode Linux's SMB client shows
// for a folder with the read-only attribute, and undoes it after the test.
func lock(t *testing.T, root string, dirs ...string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	for _, d := range dirs {
		p := filepath.Join(root, d)
		os.Chmod(p, 0o555)
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	}
}

func TestUnlockSMB(t *testing.T) {
	for _, smb := range []bool{false, true} {
		dir := t.TempDir()
		os.MkdirAll(filepath.Join(dir, "ar/al"), 0o755)
		os.WriteFile(filepath.Join(dir, "ar/al/t.flac"), []byte("old"), 0o444)
		lock(t, dir, "ar/al", "ar")
		r, err := openRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		r.smb, r.network = smb, smb
		mode := func(rel string) os.FileMode { st, _ := os.Stat(filepath.Join(dir, rel)); return st.Mode().Perm() }

		if got := r.writable(filepath.Join(dir, "ar/al")); got != smb {
			t.Errorf("smb=%v: writable says %v", smb, got)
		}
		f, err := r.Create("ar/al/.new")
		if !smb {
			// Off SMB the missing bits are a real permission: left alone.
			if !errors.Is(err, unix.EACCES) || mode("ar/al") != 0o555 {
				t.Errorf("smb=false: create gave %v and the folder is %v", err, mode("ar/al"))
			}
			continue
		}
		if err != nil {
			t.Fatalf("create in a flagged folder: %v", err)
		}
		f.WriteString("new")
		f.Close()
		if mode("ar/al") != 0o755 {
			t.Errorf("the folder is still %v", mode("ar/al"))
		}
		if err := r.Replace("ar/al/.new", "ar/al/t.flac"); err != nil {
			t.Errorf("replace a flagged file: %v", err)
		}
		if left, _ := os.ReadDir(filepath.Join(dir, "ar/al")); len(left) != 1 {
			t.Errorf("left behind %v", left)
		}
		// A new folder beneath a flagged one.
		if f, err := r.Create("ar/al2/t.flac"); err != nil {
			t.Errorf("create beneath a flagged folder: %v", err)
		} else {
			f.Close()
		}
		// No permission to enter is a real denial, flag or not.
		os.Mkdir(filepath.Join(dir, "shut"), 0o000)
		t.Cleanup(func() { os.Chmod(filepath.Join(dir, "shut"), 0o755) })
		if r.writable(filepath.Join(dir, "shut")) {
			t.Error("writable says yes to a folder it can't enter")
		}
	}
}
