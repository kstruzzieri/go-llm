//go:build darwin

package tools

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// testACE is one access control entry of a synthetic filesec.
type testACE struct {
	who           [16]byte
	flags, rights uint32
}

// filesecOf is the native filesec holding aces under ACL-level flags, as the
// kernel returns it (sys/kauth.h): magic, owner and group GUIDs (zero here),
// entry count, ACL flags, then 24 bytes per entry.
func filesecOf(aclFlags uint32, aces ...testACE) []byte {
	b := make([]byte, filesecHeader, filesecHeader+aceSize*len(aces))
	binary.NativeEndian.PutUint32(b, filesecMagic)
	binary.NativeEndian.PutUint32(b[36:], uint32(len(aces)))
	binary.NativeEndian.PutUint32(b[40:], aclFlags)
	for _, e := range aces {
		b = append(b, e.who[:]...)
		b = binary.NativeEndian.AppendUint32(b, e.flags)
		b = binary.NativeEndian.AppendUint32(b, e.rights)
	}
	return b
}

// getReply wraps data as fgetattrlist returns ATTR_CMN_EXTENDED_SECURITY:
// the reply's length, then the attribute reference (offset from the
// reference itself, length), then the data right after it.
func getReply(data []byte) []byte {
	b := make([]byte, 12, 12+len(data))
	binary.NativeEndian.PutUint32(b[4:], 8)
	binary.NativeEndian.PutUint32(b[8:], uint32(len(data)))
	b = append(b, data...)
	binary.NativeEndian.PutUint32(b, uint32(len(b)))
	return b
}

// getReplyAt is getReply with the data at offset off from the reference,
// zero-padded before it.
func getReplyAt(off int, data []byte) []byte {
	b := make([]byte, 4+off, 4+off+len(data))
	binary.NativeEndian.PutUint32(b[4:], uint32(off))
	binary.NativeEndian.PutUint32(b[8:], uint32(len(data)))
	b = append(b, data...)
	binary.NativeEndian.PutUint32(b, uint32(len(b)))
	return b
}

// put32 returns a copy of b with v at offset at.
func put32(b []byte, at int, v uint32) []byte {
	c := bytes.Clone(b)
	binary.NativeEndian.PutUint32(c[at:], v)
	return c
}

// oracleUUID is the directory service's UUID for a user (-u uid) or group
// (-g gid), read by dsmemberutil: an answer independent of the bindings.
func oracleUUID(t *testing.T, kind, id string) [16]byte {
	t.Helper()
	out, err := exec.Command("/usr/bin/dsmemberutil", "getuuid", kind, id).Output()
	if err != nil {
		t.Fatalf("dsmemberutil getuuid %s %s: %v", kind, id, err)
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(string(out)), "-", ""))
	if err != nil || len(raw) != 16 {
		t.Fatalf("dsmemberutil getuuid %s %s: %q", kind, id, out)
	}
	return [16]byte(raw)
}

// everyoneUUID is the well-known group every user belongs to.
var everyoneUUID = [16]byte{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0, 0, 0, 0x0c}

// aclTempDir is a temporary folder whose ACLs and user locks are cleared at
// the end, pass or fail, so its removal succeeds.
func aclTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Cleanup(func() {
		_ = exec.Command("chflags", "-R", "nouchg,nouappnd", d).Run()
		_ = exec.Command("chmod", "-RN", d).Run()
	})
	return d
}

// searchFD and fileFD open p as the holder does: a directory for search
// only, a file nonblocking; both no-follow and close-on-exec.
func searchFD(p string) (int, error) {
	return unix.Open(p, workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func fileFD(p string) (int, error) {
	return unix.Open(p, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// mustOpen opens p with open, closing it at the end of the test.
func mustOpen(t *testing.T, p string, open func(string) (int, error)) int {
	t.Helper()
	fd, err := open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// readFresh reads p's ACL through a descriptor of its own.
func readFresh(t *testing.T, p string, open func(string) (int, error)) rawACL {
	t.Helper()
	fd, err := open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer func() { _ = unix.Close(fd) }()
	a, err := readACL(fd)
	if err != nil {
		t.Fatalf("readACL %s: %v", p, err)
	}
	return a
}

// install sets a, or removes the ACL for nil, through fd.
func install(t *testing.T, fd int, a rawACL) {
	t.Helper()
	p, err := prepareACL(a)
	if err != nil {
		t.Fatalf("prepareACL: %v", err)
	}
	defer p.free()
	if err := p.set(fd); err != nil {
		t.Fatalf("set: %v", err)
	}
}

// grantRestore grants rights to me through fd, reads the installed ACL on a
// fresh descriptor, restores the saved ACL and requires its exact bytes back.
// wantSaved and wantGranted are the raw lengths, 0 meaning absent.
func grantRestore(t *testing.T, p string, open func(string) (int, error), fd int, me [16]byte, rights uint32, wantSaved, wantGranted int) {
	t.Helper()
	saved := readFresh(t, p, open)
	if len(saved) != wantSaved || (wantSaved == 0) != (saved == nil) {
		t.Fatalf("saved ACL length %d (nil %v), want %d", len(saved), saved == nil, wantSaved)
	}
	frozen := rawACL(bytes.Clone(saved))
	exp, err := saved.withAllow(me, rights)
	if err != nil {
		t.Fatalf("withAllow: %v", err)
	}
	if !bytes.Equal(saved, frozen) {
		t.Fatal("withAllow changed the saved bytes")
	}
	if len(exp) != wantGranted {
		t.Fatalf("expected grant length %d, want %d", len(exp), wantGranted)
	}
	if w, f, r := exp.ace(0); w != me || f != acePermit || r != rights {
		t.Fatalf("leading entry %x flags %#x rights %#x, want %x %#x %#x", w, f, r, me, acePermit, rights)
	}
	install(t, fd, exp)
	got := readFresh(t, p, open)
	if !got.sameACL(exp) || len(got) != wantGranted {
		t.Fatalf("installed ACL (%d bytes) differs from the expected grant (%d bytes)", len(got), len(exp))
	}
	// Independently of withAllow: one more entry, the snapshot's ACL flags,
	// the user's allow first, then the snapshot's own entries byte for byte.
	if got.count() != frozen.count()+1 || got.aclFlags() != frozen.aclFlags() {
		t.Fatalf("installed %d entries under flags %#x, want %d under %#x", got.count(), got.aclFlags(), frozen.count()+1, frozen.aclFlags())
	}
	if w, f, r := got.ace(0); w != me || f != acePermit || r != rights {
		t.Fatalf("installed leading entry %x flags %#x rights %#x", w, f, r)
	}
	if frozen != nil && !bytes.Equal(got[filesecHeader+aceSize:], frozen[filesecHeader:]) {
		t.Fatalf("installed entries after the grant %x, want the snapshot's %x", got[filesecHeader+aceSize:], frozen[filesecHeader:])
	}
	install(t, fd, saved)
	after := readFresh(t, p, open)
	if (after == nil) != (saved == nil) || !bytes.Equal(after, saved) {
		t.Fatalf("restored ACL %x (nil %v), want %x (nil %v)", after, after == nil, saved, saved == nil)
	}
	var st unix.Stat_t
	_ = unix.Fstat(fd, &st)
	t.Logf("%s (mode %#o): raw %d -> %d -> %d bytes, ACL flags %#x, entries %d -> %d",
		filepath.Base(p), st.Mode&unix.S_IFMT, len(saved), len(got), len(after), saved.aclFlags(), saved.count(), got.count())
}

func TestDarwinACLDescriptorRoundTrip(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	me := oracleUUID(t, "-u", strconv.Itoa(os.Geteuid()))
	base := aclTempDir(t)
	user, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSpace(string(user))
	folder := func(t *testing.T, leaf, setup string) (string, int) {
		t.Helper()
		p := filepath.Join(base, leaf)
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		runIn(t, base, strings.ReplaceAll(setup, "$U", name))
		return p, mustOpen(t, p, searchFD)
	}

	t.Run("absent-then-empty", func(t *testing.T) { // m13 N, O, O2
		p, fd := folder(t, "n", "")
		if a := readFresh(t, p, searchFD); a != nil {
			t.Fatalf("fresh folder ACL %x, want absent (nil)", a)
		}
		install(t, fd, filesecOf(0))
		if a := readFresh(t, p, searchFD); a == nil || len(a) != filesecHeader || a.count() != 0 {
			t.Fatalf("after an empty set: %x, want a present-empty 44-byte filesec", a)
		}
		p2, fd2 := folder(t, "o2", `chmod +a "$U allow list" o2 && chmod -a "$U allow list" o2`)
		if a := readFresh(t, p2, searchFD); a == nil || len(a) != filesecHeader || a.count() != 0 {
			t.Fatalf("after chmod +a/-a: %x, want a present-empty 44-byte filesec", a)
		}
		grantRestore(t, p2, searchFD, fd2, me, rightListDirectory, 44, 68)
	})
	t.Run("grant-absent", func(t *testing.T) { // m13 P, absent snapshot: 0 -> 68 -> 0
		p, fd := folder(t, "p1", "")
		grantRestore(t, p, searchFD, fd, me, rightListDirectory, 0, 68)
	})
	t.Run("grant-present", func(t *testing.T) { // m13 P, two entries one inherited: 92 -> 116 -> 92
		p, fd := folder(t, "p2", `chmod +a "everyone deny delete" p2 && chmod +ai "$U allow search" p2`)
		a := readFresh(t, p, searchFD)
		if a.count() != 2 {
			t.Fatalf("fixture ACL %x, want two entries", a)
		}
		if _, f, _ := a.ace(1); f&aceInherited == 0 {
			t.Fatalf("fixture ACL %x, want two entries, the second inherited", a)
		}
		grantRestore(t, p, searchFD, fd, me, rightListDirectory, 92, 116)
	})
	t.Run("flagged", func(t *testing.T) { // m13 Q: 68 -> 92 -> 68 with ACL_FLAG_NO_INHERIT
		p, fd := folder(t, "q", "")
		install(t, fd, filesecOf(aclNoInherit, testACE{me, aceDeny, rightDelete}))
		if a := readFresh(t, p, searchFD); a.aclFlags() != aclNoInherit || a.count() != 1 {
			t.Fatalf("fixture ACL %x, want one entry under KAUTH_ACL_NO_INHERIT", a)
		}
		grantRestore(t, p, searchFD, fd, me, rightListDirectory, 68, 92)
	})
	t.Run("empty-with-flag", func(t *testing.T) { // m15 W, X: 44 -> 68 -> 44
		for i, flags := range []uint32{0, aclNoInherit} {
			p, fd := folder(t, "w"+strconv.Itoa(i), "")
			install(t, fd, filesecOf(flags))
			a := readFresh(t, p, searchFD)
			if a == nil || len(a) != filesecHeader || a.aclFlags() != flags {
				t.Fatalf("fixture ACL %x, want present-empty with ACL flags %#x", a, flags)
			}
			grantRestore(t, p, searchFD, fd, me, rightDeleteChild, 44, 68)
		}
	})
	t.Run("admitted-inheritance", func(t *testing.T) {
		staff := oracleUUID(t, "-g", "20")
		entries := []testACE{
			{me, acePermit | aceFileInherit, rightListDirectory},
			{everyoneUUID, aceDeny | aceDirInherit, rightDelete},
			{me, acePermit | aceFileInherit | aceLimitInherit, rightSearch},
			{me, aceDeny | aceDirInherit | aceOnlyInherit, rightWriteData},
			{staff, acePermit | aceFileInherit | aceDirInherit, rightReadAttributes},
			{everyoneUUID, aceDeny | aceInherited, rightDeleteChild},
		}
		for i, flags := range []uint32{0, aclNoInherit} {
			p, fd := folder(t, "i"+strconv.Itoa(i), "")
			want := filesecOf(flags, entries...)
			install(t, fd, want)
			got := readFresh(t, p, searchFD)
			if !got.sameACL(rawACL(want)) || !bytes.Equal(got[36:], want[36:]) {
				t.Fatalf("ACL flags %#x: installed %x, want entries %x in order", flags, got, want)
			}
			n := len(want)
			grantRestore(t, p, searchFD, fd, me, rightDelete, n, n+aceSize)
		}
		p, fd := folder(t, "native", `chmod +a "$U allow list,search,file_inherit,directory_inherit" native`)
		a := readFresh(t, p, searchFD)
		if a.count() != 1 {
			t.Fatalf("native fixture ACL %x, want one entry", a)
		}
		if w, f, r := a.ace(0); w != me || f != acePermit|aceFileInherit|aceDirInherit || r != rightListDirectory|rightSearch {
			t.Fatalf("native entry %x, want one allow for the user with file and directory inheritance", a)
		}
		grantRestore(t, p, searchFD, fd, me, rightDelete, 68, 92)
	})
	t.Run("file", func(t *testing.T) { // a nonblocking no-follow file descriptor
		p := filepath.Join(base, "f")
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		fd := mustOpen(t, p, fileFD)
		grantRestore(t, p, fileFD, fd, me, rightDelete, 0, 68)
		install(t, fd, filesecOf(0, testACE{me, aceDeny, rightDelete}))
		grantRestore(t, p, fileFD, fd, me, rightDelete, 68, 92)
	})
	t.Run("uuid-and-membership", func(t *testing.T) {
		euid := os.Geteuid()
		u, err := checkedUserUUID(uint32(euid))
		if err != nil || u != me {
			t.Fatalf("checkedUserUUID = %x, %v; want %x", u, err, me)
		}
		for _, gid := range []string{"0", "12", "20", "80"} {
			out, err := exec.Command("/usr/bin/dsmemberutil", "checkmembership", "-u", strconv.Itoa(euid), "-g", gid).Output()
			if err != nil {
				t.Fatalf("dsmemberutil checkmembership -g %s: %v", gid, err)
			}
			want := strings.Contains(string(out), "is a member")
			got, err := mbrMember(u, oracleUUID(t, "-g", gid))
			if err != nil || got != want {
				t.Errorf("mbrMember(gid %s) = %v, %v; dsmemberutil says member %v", gid, got, err, want)
			}
		}
		if m, err := mbrMember(u, everyoneUUID); err != nil || !m {
			t.Errorf("mbrMember(everyone) = %v, %v; want true", m, err)
		}
		// The principals deniesDelete classifies by UUID are the directory's
		// everyone, owner and group groups.
		for gid, u := range map[string][16]byte{"12": wkgEveryone, "10": wkgOwner, "16": wkgGroup} {
			if want := oracleUUID(t, "-g", gid); u != want {
				t.Errorf("gid %s: classified UUID %x, directory says %x", gid, u, want)
			}
		}
		if wkgEveryone != everyoneUUID {
			t.Error("the test's everyone UUID differs from the code's")
		}
	})
}

func TestDarwinACLValidation(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	me := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	one := filesecOf(0, testACE{me, aceDeny, rightDelete})
	full := make([]testACE, aclMaxEntries)
	for i := range full {
		full[i] = testACE{me, acePermit, rightSearch}
	}
	t.Run("representations", func(t *testing.T) {
		good := getReply(one)
		for _, c := range []struct {
			name  string
			reply []byte
		}{
			{"short GET header", good[:8]},
			{"reply length past the returned bytes", put32(good, 0, uint32(len(good)+4))},
			{"reply length below its header", put32(good, 0, 8)},
			{"signed offset underflow", put32(good, 4, 0xfffffffc)},
			{"offset overlapping the fixed data", put32(good, 4, 4)},
			{"extent past the returned length", put32(good, 8, uint32(len(one)+4))},
			{"invalid magic", put32(good, 12, filesecMagic+1)},
			{"truncated header", getReply(one[:40])},
			{"truncated entry", getReply(one[:len(one)-4])},
			{"count beyond the entries", getReply(put32(one, 36, 2))},
			{"count beyond 128", getReply(filesecOf(0, append(full, full[0])...))},
			{"KAUTH_FILESEC_NOACL", getReply(put32(filesecOf(0), 36, filesecNoACL))},
			{"zero-length attribute at a negative offset", put32(getReply(nil), 4, 0xfffffff8)},
			{"zero-length attribute past the reply", put32(getReply(nil), 4, 12)},
			{"zero-length attribute overlapping the fixed data", put32(getReply(nil), 4, 4)},
			{"zero-length attribute inside a longer reply", put32(getReply(filesecOf(0)), 8, 0)},
			{"unaligned offset", getReplyAt(9, one)},
		} {
			if a, err := decodeACL(c.reply); err == nil {
				t.Errorf("%s: decodeACL = %x, nil; want an error", c.name, a)
			}
		}
		if a, err := decodeACL(getReply(nil)); err != nil || a != nil {
			t.Errorf("zero-length attribute: %x, %v; want absent (nil, nil)", a, err)
		}
		if a, err := decodeACL(getReply(filesecOf(aclNoInherit))); err != nil || a == nil || len(a) != filesecHeader || a.aclFlags() != aclNoInherit {
			t.Errorf("present-empty: %x, %v; want 44 bytes with the flag", a, err)
		}
		reply := getReply(one)
		a, err := decodeACL(reply)
		if err != nil || !bytes.Equal(a, one) {
			t.Fatalf("one entry: %x, %v", a, err)
		}
		reply[20] ^= 0xff
		if !bytes.Equal(a, one) {
			t.Error("decodeACL returned bytes that alias the reply; want an owned copy")
		}
	})
	t.Run("syscall error", func(t *testing.T) {
		if a, err := readACL(-1); a != nil || !errors.Is(err, unix.EBADF) {
			t.Errorf("readACL(-1) = %x, %v; want nil and EBADF", a, err)
		}
	})
	t.Run("full", func(t *testing.T) {
		a, err := decodeACL(getReply(filesecOf(0, full...)))
		if err != nil || a.count() != aclMaxEntries {
			t.Fatalf("128 entries: count %d, %v; want readable", a.count(), err)
		}
		frozen := bytes.Clone(a)
		if g, err := a.withAllow(me, rightDelete); err == nil {
			t.Errorf("withAllow on a full ACL = %d bytes, nil; want an error", len(g))
		}
		if !bytes.Equal(a, frozen) {
			t.Error("a refused withAllow changed the saved bytes")
		}
	})
	t.Run("preflight", func(t *testing.T) {
		for _, c := range []struct {
			name string
			fs   []byte
		}{
			{"KAUTH_ACL_DEFER_INHERIT", filesecOf(1<<16, testACE{me, aceDeny, rightDelete})},
			{"tentative ACL_FLAG_DEFER_INHERIT (private bit 0)", filesecOf(1<<0, testACE{me, aceDeny, rightDelete})},
			{"private bit 3", filesecOf(1<<3, testACE{me, aceDeny, rightDelete})},
			{"unknown ACL flag", filesecOf(1<<20, testACE{me, aceDeny, rightDelete})},
			{"KAUTH_ACE_SUCCESS", filesecOf(0, testACE{me, aceDeny | 1<<9, rightDelete})},
			{"KAUTH_ACE_FAILURE", filesecOf(0, testACE{me, aceDeny | 1<<10, rightDelete})},
			{"unknown entry flag", filesecOf(0, testACE{me, aceDeny | 1<<12, rightDelete})},
			{"kind 0", filesecOf(0, testACE{me, 0, rightDelete})},
			{"kind audit", filesecOf(0, testACE{me, 3, rightDelete})},
			{"kind alarm", filesecOf(0, testACE{me, 4, rightDelete})},
			{"kind 5", filesecOf(0, testACE{me, 5, rightDelete})},
		} {
			a, err := decodeACL(getReply(c.fs))
			if err != nil {
				t.Errorf("%s: the snapshot must read (%v); preflight refuses the change", c.name, err)
				continue
			}
			frozen := bytes.Clone(a)
			if g, err := a.withAllow(me, rightDelete); err == nil {
				t.Errorf("%s: withAllow = %d bytes, nil; want a preflight refusal", c.name, len(g))
			}
			if p, err := prepareACL(a); err == nil {
				p.free()
				t.Errorf("%s: prepareACL succeeded; want a preflight refusal", c.name)
			}
			if !bytes.Equal(a, frozen) {
				t.Errorf("%s: a refusal changed the saved bytes", c.name)
			}
		}
		for _, flags := range []uint32{0, aclNoInherit} {
			saved := rawACL(filesecOf(flags,
				testACE{me, acePermit | aceInherited | aceFileInherit, rightSearch},
				testACE{everyoneUUID, aceDeny | aceDirInherit | aceLimitInherit | aceOnlyInherit, rightDelete}))
			g, err := saved.withAllow(me, rightDeleteChild|rightAddFile)
			if err != nil {
				t.Fatalf("admitted flags %#x: %v", flags, err)
			}
			want := filesecOf(flags,
				testACE{me, acePermit, rightDeleteChild | rightAddFile},
				testACE{me, acePermit | aceInherited | aceFileInherit, rightSearch},
				testACE{everyoneUUID, aceDeny | aceDirInherit | aceLimitInherit | aceOnlyInherit, rightDelete})
			if !bytes.Equal(g, want) {
				t.Errorf("admitted flags %#x: grant %x, want %x", flags, g, want)
			}
		}
		if g, err := rawACL(nil).withAllow(me, rightDelete); err != nil || !bytes.Equal(g, filesecOf(0, testACE{me, acePermit, rightDelete})) {
			t.Errorf("grant on an absent ACL = %x, %v; want one entry under a native header", g, err)
		}
	})
	t.Run("sameACL", func(t *testing.T) {
		a := rawACL(one)
		for _, c := range []struct {
			name string
			b    rawACL
			want bool
		}{
			{"itself", rawACL(bytes.Clone(one)), true},
			{"other owner GUID", rawACL(put32(one, 4, 7)), true},
			{"absent", nil, false},
			{"present-empty", rawACL(filesecOf(0)), false},
			{"other ACL flags", rawACL(put32(one, 40, aclNoInherit)), false},
			{"other entry flags", rawACL(put32(one, 60, aceDeny|aceInherited)), false},
			{"other rights", rawACL(put32(one, 64, rightDeleteChild)), false},
			{"other qualifier", rawACL(put32(one, 44, 7)), false},
		} {
			if got := a.sameACL(c.b); got != c.want {
				t.Errorf("%s: sameACL = %v, want %v", c.name, got, c.want)
			}
		}
		two := rawACL(filesecOf(0, testACE{me, aceDeny, rightDelete}, testACE{everyoneUUID, acePermit, rightSearch}))
		swapped := rawACL(filesecOf(0, testACE{everyoneUUID, acePermit, rightSearch}, testACE{me, aceDeny, rightDelete}))
		if two.sameACL(swapped) {
			t.Error("sameACL ignores entry order")
		}
		if !rawACL(nil).sameACL(nil) || rawACL(nil).sameACL(rawACL(filesecOf(0))) {
			t.Error("absent must equal only absent")
		}
	})
	t.Run("user UUID", func(t *testing.T) {
		known := [16]byte{0x12, 0x34, 0x56, 0x78, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
		for _, c := range []struct {
			name string
			u    [16]byte
			id   uint32
			typ  int32
			ok   bool
		}{
			{"round trip", known, 501, idTypeUID, true},
			{"null", [16]byte{}, 501, idTypeUID, false},
			{"well-known", everyoneUUID, 501, idTypeUID, false},
			{"group type", known, 501, 1, false},
			{"other user", known, 502, idTypeUID, false},
		} {
			if err := admitUserUUID(501, c.u, c.id, c.typ); (err == nil) != c.ok {
				t.Errorf("%s: admitUserUUID = %v, want ok %v", c.name, err, c.ok)
			}
		}
	})
}

func TestDarwinDeletePrincipal(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	me := [16]byte{0x11, 1}
	group := [16]byte{0x22, 2}
	other := [16]byte{0x33, 3}
	errUnknown := errors.New("membership unknown")
	ownerAt := [16]byte{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0, 0, 0, 0x0a}
	groupAt := [16]byte{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0, 0, 0, 0x10}
	member := func(answers map[[16]byte]bool, fail bool, calls *int) func([16]byte, [16]byte) (bool, error) {
		return func(u, g [16]byte) (bool, error) {
			*calls++
			if u != me {
				t.Fatalf("membership asked for user %x", u)
			}
			if fail {
				return false, errUnknown
			}
			return answers[g], nil
		}
	}
	for _, c := range []struct {
		name    string
		aces    []testACE
		answers map[[16]byte]bool
		fail    bool
		want    bool
		calls   int
	}{
		{"applicable user", []testACE{{me, aceDeny, rightDelete}}, nil, false, true, 0},
		{"member group", []testACE{{group, aceDeny, rightDelete}}, map[[16]byte]bool{group: true}, false, true, 1},
		{"nonmember group", []testACE{{group, aceDeny, rightDelete}}, nil, false, false, 1},
		{"another user", []testACE{{other, aceDeny, rightDelete}}, nil, false, false, 1},
		{"inherit-only", []testACE{{me, aceDeny | aceOnlyInherit | aceDirInherit, rightDelete}}, nil, false, false, 0},
		{"inherited, not inherit-only", []testACE{{me, aceDeny | aceInherited, rightDelete}}, nil, false, true, 0},
		{"preceding effective allow", []testACE{{me, acePermit, rightDelete}, {me, aceDeny, rightDelete}}, nil, false, false, 0},
		{"preceding allow of other rights", []testACE{{me, acePermit, rightListDirectory}, {me, aceDeny, rightDelete}}, nil, false, true, 0},
		{"deny of other rights only", []testACE{{me, aceDeny, rightDeleteChild | rightAddFile}}, nil, false, false, 0},
		{"generic write", []testACE{{me, aceDeny, genericWrite}}, nil, false, true, 0},
		{"generic all", []testACE{{me, aceDeny, genericAll}}, nil, false, true, 0},
		{"indeterminate membership", []testACE{{group, aceDeny, rightDelete}}, nil, true, false, 1},
		{"indeterminate before the user's deny", []testACE{{group, acePermit, rightDelete}, {me, aceDeny, rightDelete}}, nil, true, false, 1},
		{"no delete bit asks nothing", []testACE{{group, aceDeny, rightSearch}, {me, aceDeny, rightDelete}}, nil, true, true, 0},
		{"nonmember allow, then the user's deny", []testACE{{group, acePermit, rightDelete}, {me, aceDeny, rightDelete}}, nil, false, true, 1},
		// OWNER@ and GROUP@ apply by the object's owner and group, which
		// membership cannot answer: unknown, so no source remedy.
		{"owner@ allow before the user's deny", []testACE{{ownerAt, acePermit, rightDelete}, {me, aceDeny, rightDelete}}, nil, false, false, 0},
		{"owner@ deny", []testACE{{ownerAt, aceDeny, rightDelete}}, nil, false, false, 0},
		{"group@ deny", []testACE{{groupAt, aceDeny, rightDelete}}, nil, false, false, 0},
		{"everyone deny", []testACE{{everyoneUUID, aceDeny, rightDelete}}, nil, false, true, 0},
		{"everyone allow before the user's deny", []testACE{{everyoneUUID, acePermit, rightDelete}, {me, aceDeny, rightDelete}}, nil, false, false, 0},
	} {
		calls := 0
		got := rawACL(filesecOf(0, c.aces...)).deniesDelete(me, member(c.answers, c.fail, &calls))
		if got != c.want || calls != c.calls {
			t.Errorf("%s: deniesDelete = %v after %d membership queries, want %v after %d", c.name, got, calls, c.want, c.calls)
		}
	}
	calls := 0
	if rawACL(nil).deniesDelete(me, member(nil, false, &calls)) || rawACL(filesecOf(0)).deniesDelete(me, member(nil, false, &calls)) {
		t.Error("an absent or empty ACL denies nothing")
	}
}
