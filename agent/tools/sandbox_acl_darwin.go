//go:build darwin

package tools

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The descriptor ACL calls through libSystem, bound by the pattern of
// getattrlistat_darwin.go (#885 §6.2): the raw extended-security attribute,
// the native ACL import and setter, the filesec removal, and the membership
// identity calls. syscall_syscall is declared in libsystem_darwin.go,
// syscall_syscall6 in getattrlistat_darwin.go and syscall_syscallPtr, for a
// call returning a pointer, in dirread_darwin.go.
//
//go:cgo_import_dynamic libc_fgetattrlist fgetattrlist "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_copy_int_native acl_copy_int_native "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_set_fd_np acl_set_fd_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_acl_free acl_free "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_filesec_init filesec_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_filesec_set_property filesec_set_property "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_filesec_free filesec_free "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_fchmodx_np fchmodx_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_mbr_uid_to_uuid mbr_uid_to_uuid "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_mbr_uuid_to_id mbr_uuid_to_id "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_mbr_check_membership mbr_check_membership "/usr/lib/libSystem.B.dylib"
var (
	libc_fgetattrlist_trampoline_addr         uintptr
	libc_acl_copy_int_native_trampoline_addr  uintptr
	libc_acl_set_fd_np_trampoline_addr        uintptr
	libc_acl_free_trampoline_addr             uintptr
	libc_filesec_init_trampoline_addr         uintptr
	libc_filesec_set_property_trampoline_addr uintptr
	libc_filesec_free_trampoline_addr         uintptr
	libc_fchmodx_np_trampoline_addr           uintptr
	libc_mbr_uid_to_uuid_trampoline_addr      uintptr
	libc_mbr_uuid_to_id_trampoline_addr       uintptr
	libc_mbr_check_membership_trampoline_addr uintptr
)

// The native filesec (sys/kauth.h:190-272): magic, owner and group GUIDs,
// entry count, ACL flags, then fixed-size entries of applicable GUID, flags
// and rights. Every field is in host byte order.
const (
	filesecMagic  = 0x012cc16d
	filesecHeader = 44 // KAUTH_FILESEC_SIZE(0)
	aceSize       = 24
	aclMaxEntries = 128 // KAUTH_ACL_MAX_ENTRIES
	filesecNoACL  = 0xffffffff

	aclNoInherit = 1 << 17 // KAUTH_ACL_NO_INHERIT, the one admitted ACL-level flag

	aceKindMask     = 0xf
	acePermit       = 1
	aceDeny         = 2
	aceInherited    = 1 << 4
	aceFileInherit  = 1 << 5
	aceDirInherit   = 1 << 6
	aceLimitInherit = 1 << 7
	aceOnlyInherit  = 1 << 8
	aceAdmitted     = aceInherited | aceFileInherit | aceDirInherit | aceLimitInherit | aceOnlyInherit

	rightListDirectory  = 1 << 1
	rightWriteData      = 1 << 2
	rightAddFile        = rightWriteData
	rightSearch         = 1 << 3
	rightDelete         = 1 << 4
	rightAddSubdir      = 1 << 5
	rightDeleteChild    = 1 << 6
	rightReadAttributes = 1 << 7
	genericAll          = 1 << 21 // expands to every right, delete included
	genericWrite        = 1 << 23 // expands to the write rights, delete included

	aclTypeExtended = 0x100 // ACL_TYPE_EXTENDED
	filesecACL      = 5     // FILESEC_ACL
	filesecRemove   = 1     // _FILESEC_REMOVE_ACL
	idTypeUID       = 0     // ID_TYPE_UID
)

// errACLUnhandled marks an ACL representation the check cannot decode or
// will not change: a failed snapshot, never an absent ACL.
var errACLUnhandled = errors.New("unhandled ACL representation")

func aclUnhandled(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errACLUnhandled}, args...)...)
}

// rawACL is a descriptor's ACL as the native filesec the kernel returned:
// owned, validated bytes. Only a successful read returns nil, for an absent
// ACL; a 44-byte value is a present ACL with no entries.
type rawACL []byte

// aclReplySize holds the reply header and the largest valid filesec.
const aclReplySize = 12 + filesecHeader + aceSize*aclMaxEntries

// readACL reads fd's ACL from its ATTR_CMN_EXTENDED_SECURITY attribute
// (fgetattrlist on the descriptor itself, so the answer is that object's).
// The caller checks the error before presence.
func readACL(fd int) (rawACL, error) {
	al := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	reply := make([]byte, aclReplySize)
	r, _, e := syscall_syscall6(libc_fgetattrlist_trampoline_addr, uintptr(fd), uintptr(unsafe.Pointer(&al)),
		uintptr(unsafe.Pointer(&reply[0])), uintptr(len(reply)), 0, 0)
	if int32(r) != 0 {
		return nil, fmt.Errorf("fgetattrlist: %w", errnoOr(e))
	}
	return decodeACL(reply)
}

// decodeACL validates an fgetattrlist reply and returns a copy of its
// filesec. Only a zero-length attribute in a well-formed reply is absent.
func decodeACL(reply []byte) (rawACL, error) {
	if len(reply) < 12 {
		return nil, aclUnhandled("reply of %d bytes", len(reply))
	}
	total := int64(binary.NativeEndian.Uint32(reply))
	if total < 12 || total > int64(len(reply)) {
		return nil, aclUnhandled("reply length %d of %d", total, len(reply))
	}
	off := int64(int32(binary.NativeEndian.Uint32(reply[4:])))
	n := int64(binary.NativeEndian.Uint32(reply[8:]))
	start := 4 + off // the reference's offset counts from the reference itself
	if off < 8 || off%4 != 0 || start+n > total {
		return nil, aclUnhandled("attribute at %d+%d outside its reply of %d", off, n, total)
	}
	if n == 0 {
		if total != 12 || off != 8 { // measured: reply length 12, offset 8
			return nil, aclUnhandled("empty attribute at %d in a reply of %d", off, total)
		}
		return nil, nil
	}
	data := rawACL(slices.Clone(reply[start : start+n]))
	if err := data.check(); err != nil {
		return nil, err
	}
	return data, nil
}

// check validates a's layout: magic, an entry count of at most 128 (never
// KAUTH_FILESEC_NOACL) and exactly that many entries. Absent passes.
func (a rawACL) check() error {
	if a == nil {
		return nil
	}
	if len(a) < filesecHeader {
		return aclUnhandled("filesec of %d bytes", len(a))
	}
	if m := binary.NativeEndian.Uint32(a); m != filesecMagic {
		return aclUnhandled("filesec magic %#x", m)
	}
	c := binary.NativeEndian.Uint32(a[36:])
	if c == filesecNoACL {
		return aclUnhandled("filesec without an ACL")
	}
	if c > aclMaxEntries || len(a) != filesecHeader+aceSize*int(c) {
		return aclUnhandled("%d entries in %d bytes", c, len(a))
	}
	return nil
}

// preflight refuses, before any change, what the check will not preserve
// (#885 call 24, sys/kauth.h:157,203): ACL-level flags other than zero or
// KAUTH_ACL_NO_INHERIT (deferred inheritance and the private low bits
// included), entries other than allow and deny, and entry flags beyond the
// inheritance ones.
func (a rawACL) preflight() error {
	if err := a.check(); err != nil || a == nil {
		return err
	}
	if f := a.aclFlags(); f != 0 && f != aclNoInherit {
		return aclUnhandled("ACL flags %#x", f)
	}
	for i := range a.count() {
		_, f, _ := a.ace(i)
		if k := f & aceKindMask; k != acePermit && k != aceDeny || f&^(aceKindMask|aceAdmitted) != 0 {
			return aclUnhandled("entry %d flags %#x", i, f)
		}
	}
	return nil
}

// count is a's entry count; absent has none.
func (a rawACL) count() int {
	if len(a) < filesecHeader {
		return 0
	}
	return int(binary.NativeEndian.Uint32(a[36:]))
}

// aclFlags is a's ACL-level flags.
func (a rawACL) aclFlags() uint32 {
	if len(a) < filesecHeader {
		return 0
	}
	return binary.NativeEndian.Uint32(a[40:])
}

// ace is a's entry i: the GUID it applies to, its flags and its rights.
func (a rawACL) ace(i int) (who [16]byte, flags, rights uint32) {
	e := a[filesecHeader+aceSize*i:]
	copy(who[:], e)
	return who, binary.NativeEndian.Uint32(e[16:]), binary.NativeEndian.Uint32(e[20:])
}

// withAllow is the expected grant: a's entries after one leading allow for
// user with exactly rights and no inheritance, under a's ACL flags (a native
// header when a is absent). It refuses what preflight refuses and a full
// ACL, and never changes a.
func (a rawACL) withAllow(user [16]byte, rights uint32) (rawACL, error) {
	if err := a.preflight(); err != nil {
		return nil, err
	}
	if rights == 0 {
		return nil, errors.New("an allow entry needs a right")
	}
	n := a.count()
	if n >= aclMaxEntries {
		return nil, aclUnhandled("ACL already holds %d entries", n)
	}
	g := make(rawACL, filesecHeader, filesecHeader+aceSize*(n+1))
	if a != nil {
		copy(g, a[:filesecHeader])
	} else {
		binary.NativeEndian.PutUint32(g, filesecMagic)
	}
	binary.NativeEndian.PutUint32(g[36:], uint32(n+1))
	g = append(g, user[:]...)
	g = binary.NativeEndian.AppendUint32(g, acePermit)
	g = binary.NativeEndian.AppendUint32(g, rights)
	if a != nil {
		g = append(g, a[filesecHeader:]...)
	}
	return g, nil
}

// sameACL reports whether a and other are the same ACL: both absent, or
// both present with the same entry count, ACL flags and entries in order.
// The filesec's owner and group GUIDs are not part of the ACL.
func (a rawACL) sameACL(other rawACL) bool {
	if a == nil || other == nil {
		return a == nil && other == nil
	}
	return len(a) >= filesecHeader && len(a) == len(other) && bytes.Equal(a[36:], other[36:])
}

// deniesDelete reports whether a establishes a denial of delete for user,
// evaluated as XNU does for the delete right alone: entries in order,
// inherit-only ones skipped, generic rights expanded; the first entry that
// applies to user (by GUID, or a group member confirms) and carries delete
// decides; everyone applies to all. An indeterminate membership answers
// false, and so does an OWNER@ or GROUP@ entry, which applies by the
// object's owner and group, not by membership: the entry's ACL is then left
// alone (§5.2 step 2).
func (a rawACL) deniesDelete(user [16]byte, member func([16]byte, [16]byte) (bool, error)) bool {
	if a.check() != nil {
		return false
	}
	for i := range a.count() {
		who, f, r := a.ace(i)
		k := f & aceKindMask
		if f&aceOnlyInherit != 0 || r&(rightDelete|genericAll|genericWrite) == 0 || k != acePermit && k != aceDeny {
			continue
		}
		applies := who == user || who == wkgEveryone
		if !applies {
			if who == wkgOwner || who == wkgGroup {
				return false // applies by the object's owner or group: unknown here
			}
			m, err := member(user, who)
			if err != nil {
				return false
			}
			applies = m
		}
		if applies {
			return k == aceDeny
		}
	}
	return false
}

// aclFDOps are the metadata calls a hold makes through a pinned view on a
// descriptor, so a recorded view sees each one with the descriptor it names:
// the ACL read and setter, the volume query (fstatfs) and the flag setter
// (fchflags).
type aclFDOps struct {
	read    func(fd int) (rawACL, error)
	set     func(p *preparedACL, fd int) error
	statfs  func(fd int, st *unix.Statfs_t) error
	chflags func(fd int, flags int) error
}

// sysACL is the native calls.
var sysACL = aclFDOps{read: readACL, set: (*preparedACL).set, statfs: unix.Fstatfs, chflags: unix.Fchflags}

// preparedACL is a native setter argument made before the setter's window:
// an imported ACL for a present one, or a filesec removing the ACL for an
// absent one.
type preparedACL struct {
	acl, filesec uintptr
}

// prepareACL imports a (acl_copy_int_native, ACL flags included), or for
// nil prepares a filesec whose FILESEC_ACL is _FILESEC_REMOVE_ACL. It
// refuses what preflight refuses.
func prepareACL(a rawACL) (*preparedACL, error) {
	if err := a.preflight(); err != nil {
		return nil, err
	}
	if a == nil {
		fs, _, e := syscall_syscallPtr(libc_filesec_init_trampoline_addr, 0, 0, 0)
		if fs == 0 {
			return nil, fmt.Errorf("filesec_init: %w", errnoOr(e))
		}
		if r, _, e := syscall_syscall(libc_filesec_set_property_trampoline_addr, fs, filesecACL, filesecRemove); int32(r) != 0 {
			_, _, _ = syscall_syscall(libc_filesec_free_trampoline_addr, fs, 0, 0) // void
			return nil, fmt.Errorf("filesec_set_property: %w", errnoOr(e))
		}
		return &preparedACL{filesec: fs}, nil
	}
	p, _, e := syscall_syscallPtr(libc_acl_copy_int_native_trampoline_addr, uintptr(unsafe.Pointer(&a[0])), 0, 0)
	runtime.KeepAlive(a)
	if p == 0 {
		return nil, fmt.Errorf("acl_copy_int_native: %w", errnoOr(e))
	}
	return &preparedACL{acl: p}, nil
}

// set installs p on fd: acl_set_fd_np for an ACL, fchmodx_np for the
// removal.
func (p *preparedACL) set(fd int) error {
	if p.filesec != 0 {
		if r, _, e := syscall_syscall(libc_fchmodx_np_trampoline_addr, uintptr(fd), p.filesec, 0); int32(r) != 0 {
			return fmt.Errorf("fchmodx_np: %w", errnoOr(e))
		}
		return nil
	}
	if r, _, e := syscall_syscall(libc_acl_set_fd_np_trampoline_addr, uintptr(fd), p.acl, aclTypeExtended); int32(r) != 0 {
		return fmt.Errorf("acl_set_fd_np: %w", errnoOr(e))
	}
	return nil
}

// free releases p's native handle; a second call does nothing.
func (p *preparedACL) free() {
	if p.acl != 0 {
		_, _, _ = syscall_syscall(libc_acl_free_trampoline_addr, p.acl, 0, 0) // nothing to do on failure
	}
	if p.filesec != 0 {
		_, _, _ = syscall_syscall(libc_filesec_free_trampoline_addr, p.filesec, 0, 0) // void
	}
	p.acl, p.filesec = 0, 0
}

// checkedUserUUID is euid's UUID, admitted only when it maps back to that
// same user (§5.2): the one principal the check's entries may name. The
// mapping holds for this invocation only.
func checkedUserUUID(euid uint32) ([16]byte, error) {
	var u [16]byte
	if r, _, _ := syscall_syscall(libc_mbr_uid_to_uuid_trampoline_addr, uintptr(euid), uintptr(unsafe.Pointer(&u)), 0); int32(r) != 0 {
		return u, fmt.Errorf("mbr_uid_to_uuid: %w", syscall.Errno(int32(r)))
	}
	var id uint32
	var typ int32
	if r, _, _ := syscall_syscall(libc_mbr_uuid_to_id_trampoline_addr, uintptr(unsafe.Pointer(&u)), uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&typ))); int32(r) != 0 {
		return u, fmt.Errorf("mbr_uuid_to_id: %w", syscall.Errno(int32(r)))
	}
	return u, admitUserUUID(euid, u, id, typ)
}

// wellKnownPrefix starts every well-known group UUID (everyone, owner@ and
// the like).
var wellKnownPrefix = []byte{0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef, 0xab, 0xcd, 0xef}

// The principals XNU classifies by exact UUID (kern_credential.c,
// kauth_wellknown_guid) whose applicability is not membership: everyone
// applies to every caller; OWNER@ and GROUP@ to the object's owner and
// owning group.
var (
	wkgEveryone = wellKnown(0x0c)
	wkgOwner    = wellKnown(0x0a)
	wkgGroup    = wellKnown(0x10)
)

// wellKnown is the well-known UUID with code c.
func wellKnown(c byte) (u [16]byte) {
	copy(u[:], wellKnownPrefix)
	u[15] = c
	return u
}

// admitUserUUID accepts u for euid only when it is neither null nor well
// known and maps back to euid as a user.
func admitUserUUID(euid uint32, u [16]byte, id uint32, typ int32) error {
	switch {
	case u == [16]byte{}:
		return errors.New("the user's UUID is null")
	case bytes.HasPrefix(u[:], wellKnownPrefix):
		return errors.New("the user's UUID is a well-known one")
	case typ != idTypeUID || id != euid:
		return fmt.Errorf("the user's UUID maps back to id %d of type %d", id, typ)
	}
	return nil
}

// mbrMember asks the membership service whether user belongs to group; any
// failure is indeterminate.
func mbrMember(user, group [16]byte) (bool, error) {
	var is int32
	if r, _, _ := syscall_syscall(libc_mbr_check_membership_trampoline_addr, uintptr(unsafe.Pointer(&user)), uintptr(unsafe.Pointer(&group)), uintptr(unsafe.Pointer(&is))); int32(r) != 0 {
		return false, fmt.Errorf("mbr_check_membership: %w", syscall.Errno(int32(r)))
	}
	return is != 0, nil
}

// errnoOr is e, or EIO for a failure that left errno unset.
func errnoOr(e syscall.Errno) error {
	if e == 0 {
		return syscall.EIO
	}
	return e
}
