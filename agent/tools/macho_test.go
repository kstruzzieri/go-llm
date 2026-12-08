package tools

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
)

// Test constants: load-command numbers and CPUs the fixtures use.
const (
	tLCLoadDylib       uint32 = 0xc
	tLCIDDylib         uint32 = 0xd
	tLCLoadWeak        uint32 = 0x80000018
	tLCReexport        uint32 = 0x8000001f
	tLCLoadUpward      uint32 = 0x80000023
	tLCRpath           uint32 = 0x8000001c
	tLCDyldEnvironment uint32 = 0x27
	tLCLazyLoad        uint32 = 0x20
	tLCChainedFixups   uint32 = 0x80000034
	tUseMarker         uint32 = 0x1a741800
)

var (
	tARM64 = machoArch{cpu: 0x0100000c, subtype: 0}
	tX8664 = machoArch{cpu: 0x01000007, subtype: 3}
)

// machoSpec describes a synthetic Mach-O file for machoFixture.
type machoSpec struct {
	fat, fat64, bigEndian bool
	slices                []machoSlice
}

// machoSlice is one image: its fat-entry CPU, its file type and its commands.
type machoSlice struct {
	cpu, subtype, fileType uint32
	loads                  []machoLoad
	rpaths                 []string
	idName                 string
	dyldEnv                string
	innerCPU, innerSubtype uint32 // 0 = same as the entry
}

// machoLoad is one dylib-style load command.
type machoLoad struct {
	cmd        uint32
	name       string
	useCommand bool // 28-byte dylib_use_command layout
	flags      uint32
}

func machoDylibCmd(o binary.ByteOrder, l machoLoad) []byte {
	hdr := 24
	if l.useCommand {
		hdr = 28
	}
	cs := (hdr + len(l.name) + 1 + 7) &^ 7
	b := make([]byte, cs)
	o.PutUint32(b[0:], l.cmd)
	o.PutUint32(b[4:], uint32(cs))
	o.PutUint32(b[8:], uint32(hdr))
	if l.useCommand {
		o.PutUint32(b[12:], tUseMarker)
		o.PutUint32(b[24:], l.flags)
	} else {
		o.PutUint32(b[12:], 2)
	}
	copy(b[hdr:], l.name)
	return b
}

func machoPathCmd(o binary.ByteOrder, cmd uint32, p string) []byte {
	cs := (12 + len(p) + 1 + 7) &^ 7
	b := make([]byte, cs)
	o.PutUint32(b[0:], cmd)
	o.PutUint32(b[4:], uint32(cs))
	o.PutUint32(b[8:], 12)
	copy(b[12:], p)
	return b
}

// machoThinRaw wraps already-encoded commands in a 64-bit header.
func machoThinRaw(o binary.ByteOrder, cpu, sub, ftype, ncmds uint32, cmds []byte) []byte {
	b := make([]byte, 32+len(cmds))
	o.PutUint32(b[0:], 0xfeedfacf)
	o.PutUint32(b[4:], cpu)
	o.PutUint32(b[8:], sub)
	o.PutUint32(b[12:], ftype)
	o.PutUint32(b[16:], ncmds)
	o.PutUint32(b[20:], uint32(len(cmds)))
	copy(b[32:], cmds)
	return b
}

func machoImage(o binary.ByteOrder, s machoSlice) []byte {
	var cmds []byte
	n := uint32(0)
	add := func(c []byte) { cmds = append(cmds, c...); n++ }
	if s.idName != "" {
		add(machoDylibCmd(o, machoLoad{cmd: tLCIDDylib, name: s.idName}))
	}
	for _, l := range s.loads {
		add(machoDylibCmd(o, l))
	}
	for _, r := range s.rpaths {
		add(machoPathCmd(o, tLCRpath, r))
	}
	if s.dyldEnv != "" {
		add(machoPathCmd(o, tLCDyldEnvironment, s.dyldEnv))
	}
	cpu, sub := s.cpu, s.subtype
	if s.innerCPU != 0 {
		cpu = s.innerCPU
	}
	if s.innerSubtype != 0 {
		sub = s.innerSubtype
	}
	return machoThinRaw(o, cpu, sub, s.fileType, n, cmds)
}

// machoFixture builds the file bytes for f. Fat slices are laid out in order
// after the table, each 8-aligned (align field 3).
func machoFixture(t testing.TB, f machoSpec) []byte {
	t.Helper()
	if len(f.slices) == 0 {
		t.Fatal("machoFixture: no slices")
	}
	var o binary.ByteOrder = binary.LittleEndian
	if f.bigEndian {
		o = binary.BigEndian
	}
	if !f.fat && !f.fat64 {
		return machoImage(o, f.slices[0])
	}
	ent := 20
	magic := uint32(0xcafebabe)
	if f.fat64 {
		ent, magic = 32, 0xcafebabf
	}
	be := binary.BigEndian
	out := make([]byte, 8+ent*len(f.slices))
	be.PutUint32(out[0:], magic)
	be.PutUint32(out[4:], uint32(len(f.slices)))
	for i, s := range f.slices {
		img := machoImage(binary.LittleEndian, s)
		off := (len(out) + 7) &^ 7
		out = append(out, make([]byte, off-len(out))...)
		out = append(out, img...)
		e := out[8+ent*i:]
		be.PutUint32(e[0:], s.cpu)
		be.PutUint32(e[4:], s.subtype)
		if f.fat64 {
			be.PutUint64(e[8:], uint64(off))
			be.PutUint64(e[16:], uint64(len(img)))
			be.PutUint32(e[24:], 3)
		} else {
			be.PutUint32(e[8:], uint32(off))
			be.PutUint32(e[12:], uint32(len(img)))
			be.PutUint32(e[16:], 3)
		}
	}
	return out
}

var errReadPastLimit = errors.New("test: read past limit")

// limitReader fails any read that reaches past limit.
type limitReader struct {
	r     io.ReaderAt
	limit int64
}

func (l limitReader) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > l.limit {
		return 0, errReadPastLimit
	}
	return l.r.ReadAt(p, off)
}

func fourLoads(use bool) []machoLoad {
	return []machoLoad{
		{cmd: tLCLoadDylib, name: "/a/one.dylib", useCommand: use},
		{cmd: tLCLoadWeak, name: "@rpath/two.dylib", useCommand: use, flags: 1},
		{cmd: tLCReexport, name: "@loader_path/three.dylib", useCommand: use, flags: 2},
		{cmd: tLCLoadUpward, name: "@executable_path/four.dylib", useCommand: use, flags: 4},
	}
}

var fourNames = []string{"/a/one.dylib", "@rpath/two.dylib", "@loader_path/three.dylib", "@executable_path/four.dylib"}

func readBytes(b []byte, arch machoArch, budget int64) (machoLoads, error) {
	return readMachOLoads(bytes.NewReader(b), int64(len(b)), arch, &budget)
}

// sameStrings compares two string lists, reporting only the field, the
// counts and the first differing index (never the strings themselves).
func sameStrings(t *testing.T, field string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d entries, want %d", field, len(got), len(want))
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s[%d] differs", field, i)
			return
		}
	}
}

// checkLoads compares two results field by field without printing names.
func checkLoads(t *testing.T, label string, got, want machoLoads) {
	t.Helper()
	if got.fileType != want.fileType {
		t.Errorf("%s: fileType %d, want %d", label, got.fileType, want.fileType)
	}
	if got.idDylibs != want.idDylibs {
		t.Errorf("%s: idDylibs %d, want %d", label, got.idDylibs, want.idDylibs)
	}
	if got.dyldEnvironment != want.dyldEnvironment {
		t.Errorf("%s: dyldEnvironment %v, want %v", label, got.dyldEnvironment, want.dyldEnvironment)
	}
	sameStrings(t, label+" libraries", got.libraries, want.libraries)
	sameStrings(t, label+" rpaths", got.rpaths, want.rpaths)
}

func isZeroLoads(m machoLoads) bool {
	return m.fileType == 0 && m.libraries == nil && m.rpaths == nil && m.idDylibs == 0 && !m.dyldEnvironment
}

func TestSeatbeltMachOThin(t *testing.T) {
	b := machoFixture(t, machoSpec{slices: []machoSlice{{
		cpu: tARM64.cpu, fileType: machoFileDylib, loads: fourLoads(false),
		rpaths: []string{"/r/one", "@loader_path/two"}, idName: "/id.dylib",
	}}})
	got, err := readBytes(b, tARM64, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	checkLoads(t, "thin", got, machoLoads{fileType: 6, libraries: fourNames, rpaths: []string{"/r/one", "@loader_path/two"}, idDylibs: 1})
	// Capability bits on a thin image's subtype still count as plain.
	binary.LittleEndian.PutUint32(b[8:], 0x80000000)
	if _, err := readBytes(b, tARM64, 1<<20); err != nil {
		t.Fatalf("thin with capability bits: %v", err)
	}
}

func TestSeatbeltMachODylibUseCommand(t *testing.T) {
	b := machoFixture(t, machoSpec{slices: []machoSlice{{
		cpu: tARM64.cpu, fileType: machoFileDylib, loads: fourLoads(true),
	}}})
	got, err := readBytes(b, tARM64, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	sameStrings(t, "use-command libraries", got.libraries, fourNames)
	// A 28-byte command cut off before its name: marker present, command 24 bytes.
	cmd := make([]byte, 24)
	binary.LittleEndian.PutUint32(cmd[0:], tLCLoadDylib)
	binary.LittleEndian.PutUint32(cmd[4:], 24)
	binary.LittleEndian.PutUint32(cmd[8:], 28)
	binary.LittleEndian.PutUint32(cmd[12:], tUseMarker)
	trunc := machoThinRaw(binary.LittleEndian, tARM64.cpu, 0, machoFileDylib, 1, cmd)
	got, err = readBytes(trunc, tARM64, 1<<20)
	if err == nil || !strings.Contains(err.Error(), "name offset past command") || !isZeroLoads(got) {
		t.Fatalf("truncated use command: err %v, zero result %v", err, isZeroLoads(got))
	}
}

func TestSeatbeltMachOFatChoosesPlainSlice(t *testing.T) {
	slices := []machoSlice{
		{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/x86/l.dylib"}}},
		{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/e/l.dylib"}}, rpaths: []string{"/e"}},
		{cpu: tARM64.cpu, subtype: 0, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/arm/l.dylib"}}, rpaths: []string{"/arm"}},
	}
	want := machoLoads{fileType: machoFileDylib, libraries: []string{"/arm/l.dylib"}, rpaths: []string{"/arm"}, idDylibs: 1}
	for _, fat64 := range []bool{false, true} {
		b := machoFixture(t, machoSpec{fat: !fat64, fat64: fat64, slices: slices})
		got, err := readBytes(b, tARM64, 1<<20)
		if err != nil {
			t.Fatalf("fat64=%v: %v", fat64, err)
		}
		checkLoads(t, "fat", got, want)
	}
	// Capability bits on the subtype still count as plain.
	capSlices := []machoSlice{slices[1], slices[2]}
	capSlices[1].subtype = 0x80000000
	capSlices[1].innerSubtype = 0x80000000
	got, err := readBytes(machoFixture(t, machoSpec{fat: true, slices: capSlices}), tARM64, 1<<20)
	if err != nil {
		t.Fatalf("capability bits: %v", err)
	}
	checkLoads(t, "capability bits", got, want)
	// The x86_64 reader picks its own slice.
	got, err = readBytes(machoFixture(t, machoSpec{fat: true, slices: slices}), tX8664, 1<<20)
	if err != nil {
		t.Fatalf("x86_64: %v", err)
	}
	checkLoads(t, "x86_64", got, machoLoads{fileType: machoFileDylib, libraries: []string{"/x86/l.dylib"}, idDylibs: 1})
}

func TestSeatbeltMachORejects(t *testing.T) {
	le, be := binary.LittleEndian, binary.BigEndian
	armDylib := machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/l"}}}
	x86Dylib := machoSlice{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib, idName: "/id"}
	thin := func() []byte { return machoFixture(t, machoSpec{slices: []machoSlice{armDylib}}) }
	fat := func(fat64 bool, s ...machoSlice) []byte {
		return machoFixture(t, machoSpec{fat: !fat64, fat64: fat64, slices: s})
	}
	raw := func(ncmds uint32, cmds []byte) []byte {
		return machoThinRaw(le, tARM64.cpu, 0, machoFileDylib, ncmds, cmds)
	}
	// rawCmd makes a size-byte command from leading 32-bit words, then s at strAt.
	rawCmd := func(size int, words []uint32, strAt int, s string) []byte {
		b := make([]byte, size)
		for i, w := range words {
			le.PutUint32(b[4*i:], w)
		}
		copy(b[strAt:], s)
		return b
	}
	patchLE := func(b []byte, off int, v uint32) []byte { le.PutUint32(b[off:], v); return b }
	patchBE := func(b []byte, off int, v uint32) []byte { be.PutUint32(b[off:], v); return b }
	// Field offsets of 32-bit fat entry i: cpu 0, subtype 4, offset 8, size 12, align 16.
	ent := func(i, field int) int { return 8 + 20*i + field }

	// Two entries, the second unselected for arm64 and invalid in one predicate each.
	twoFat := func() []byte { return fat(false, armDylib, x86Dylib) }
	insideTable := patchBE(patchBE(twoFat(), ent(1, 8), 8), ent(1, 12), 32)
	unselOverflow := func() []byte {
		b := fat(true, armDylib, x86Dylib)
		be.PutUint64(b[8+32+8:], 0xFFFFFFFFFFFFFFF0)
		be.PutUint64(b[8+32+16:], 0x20)
		return b
	}()
	unselTooSmall := patchBE(twoFat(), ent(1, 12), 8)
	overlap := func() []byte { b := twoFat(); copy(b[ent(1, 8):ent(1, 12)], b[ent(0, 8):ent(0, 12)]); return b }()
	// Over-alignment with an offset aligned to 65536, so only the align field is wrong.
	alignHuge := func() []byte {
		b := fat(false, armDylib)
		off := int(be.Uint32(b[ent(0, 8):]))
		nb := make([]byte, 65536+len(b)-off)
		copy(nb, b[:off])
		copy(nb[65536:], b[off:])
		patchBE(nb, ent(0, 8), 65536)
		return patchBE(nb, ent(0, 16), 16)
	}()
	// A valid fat image embedded as the selected slice.
	nested := func() []byte {
		b := fat(false, armDylib)
		off := int(be.Uint32(b[ent(0, 8):]))
		inner := fat(false, armDylib)
		nb := append(append([]byte{}, b[:off]...), inner...)
		return patchBE(nb, ent(0, 12), uint32(len(inner)))
	}()
	zeroCPU := machoFixture(t, machoSpec{slices: []machoSlice{{fileType: machoFileDylib}}})
	feedface := patchLE(thin(), 0, 0xfeedface)
	badMagic := patchLE(thin(), 0, 0)
	f1 := fat(false, armDylib)
	dylibCmd := func(cs int, nameoff uint32, marker uint32, name string) []byte {
		return rawCmd(cs, []uint32{tLCLoadDylib, uint32(cs), nameoff, marker}, int(nameoff), name)
	}
	rows := []struct {
		name, want string
		file       []byte
		arch       machoArch
		limit      int64 // > 0: reads past it fail
	}{
		{"empty", "short file", nil, tARM64, 0},
		{"bad magic", "not a 64-bit", badMagic, tARM64, 0},
		{"32-bit", "not a 64-bit", feedface, tARM64, 0},
		{"big-endian thin", "not a 64-bit", machoFixture(t, machoSpec{bigEndian: true, slices: []machoSlice{armDylib}}), tARM64, 0},
		{"thin foreign cpu", "image CPU", thin(), tX8664, 0},
		{"thin arm64e", "image CPU", machoFixture(t, machoSpec{slices: []machoSlice{{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib}}}), tARM64, 0},
		{"arm64e-only fat", "no slice for this CPU", fat(false, machoSlice{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib}), tARM64, 0},
		{"foreign-only fat", "no slice for this CPU", fat(false, machoSlice{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib}), tARM64, 0},
		{"zero arch on a zero-CPU image", "no architecture", zeroCPU, machoArch{}, 0},
		{"sizeofcmds past end", "load commands past end", patchLE(thin(), 20, uint32(len(thin()))), tARM64, 32},
		{"ncmds over sizeofcmds/8", "too many load commands", patchLE(thin(), 16, 1000), tARM64, 32},
		{"cmdsize not multiple of 8", "not 8-aligned", raw(1, dylibCmd(28, 24, 2, "a")), tARM64, 0},
		{"dylib cmdsize below 24", "dylib command too small", raw(1, rawCmd(16, []uint32{tLCLoadDylib, 16}, 0, "")), tARM64, 0},
		{"rpath cmdsize below 12", "rpath command too small", raw(1, rawCmd(8, []uint32{tLCRpath, 8}, 0, "")), tARM64, 0},
		{"generic cmdsize below 8", "load command too small", raw(1, rawCmd(8, []uint32{0x2, 0}, 0, "")), tARM64, 0},
		{"cmdsize overruns sizeofcmds", "overruns its area", raw(1, rawCmd(32, []uint32{0x2, 64}, 0, "")), tARM64, 0},
		{"commands leave trailing bytes", "do not fill", raw(1, rawCmd(16, []uint32{0x2, 8}, 0, "")), tARM64, 0},
		{"fewer commands than ncmds", "load command past end", raw(2, rawCmd(16, []uint32{0x2, 16}, 0, "")), tARM64, 0},
		{"dylib name offset below 24", "name offset below layout", raw(1, dylibCmd(32, 20, 2, "a")), tARM64, 0},
		{"use-command name offset below 28", "name offset below layout", raw(1, dylibCmd(40, 24, tUseMarker, "a")), tARM64, 0},
		{"dylib name offset at cmdsize", "name offset past command", raw(1, dylibCmd(32, 32, 2, "")), tARM64, 0},
		{"dylib name without NUL", "not terminated", raw(1, dylibCmd(32, 24, 2, "AAAAAAAA")), tARM64, 0},
		{"rpath offset below 12", "name offset below layout", raw(1, rawCmd(16, []uint32{tLCRpath, 16, 8}, 12, "a")), tARM64, 0},
		{"rpath without NUL", "not terminated", raw(1, rawCmd(16, []uint32{tLCRpath, 16, 12}, 12, "AAAA")), tARM64, 0},
		{"zero arches", "fat arch count", patchBE(fat(false, armDylib), 4, 0), tARM64, 0},
		{"fat table past end", "fat table past end", patchBE(fat(false, armDylib), 4, 30), tARM64, 0},
		{"slice past end", "out of file", f1[:len(f1)-1], tARM64, 0},
		{"slices overlap", "overlap", overlap, tARM64, 0},
		{"unselected slice inside the table", "inside table", insideTable, tARM64, 0},
		{"unselected slice too small", "too small", unselTooSmall, tARM64, 0},
		{"slice misaligned", "misaligned", patchBE(fat(false, armDylib), ent(0, 16), 6), tARM64, 0},
		{"align over 15", "align field", alignHuge, tARM64, 0},
		{"nested fat", "not a 64-bit", nested, tARM64, 0},
		{"inner cpu differs", "image CPU", fat(false, machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, innerCPU: tX8664.cpu}), tARM64, 0},
		{"inner subtype differs", "image CPU", fat(false, machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, innerSubtype: 2}), tARM64, 0},
		{"unselected fat64 offset+size overflows", "overflows", unselOverflow, tARM64, 0},
	}
	// Controls: the unmodified inputs these rows start from are accepted.
	for _, ok := range [][]byte{thin(), f1, twoFat(), fat(true, armDylib, x86Dylib)} {
		if _, err := readBytes(ok, tARM64, 1<<20); err != nil {
			t.Fatalf("control rejected: %v", err)
		}
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			budget := int64(1 << 24)
			var r io.ReaderAt = bytes.NewReader(tc.file)
			if tc.limit > 0 {
				r = limitReader{r, tc.limit}
			}
			got, err := readMachOLoads(r, int64(len(tc.file)), tc.arch, &budget)
			if err == nil {
				t.Fatal("accepted")
			}
			if errors.Is(err, errReadPastLimit) {
				t.Fatalf("read the command table before rejecting: %v", err)
			}
			if errors.Is(err, errSeatbeltLibraryBudget) {
				t.Fatal("ordinary malformation reported as a work bound")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("rejected at another stage: %v (want %q)", err, tc.want)
			}
			if !isZeroLoads(got) {
				t.Fatal("non-zero result with error")
			}
		})
	}
}

func TestSeatbeltMachOWorkBounds(t *testing.T) {
	le := binary.LittleEndian
	arm := machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/l"}}}
	fatOf := func(n int) []byte {
		s := make([]machoSlice, n)
		for i := range s {
			s[i] = arm
			if i > 0 {
				s[i].cpu, s[i].subtype = tX8664.cpu, 3
			}
		}
		return machoFixture(t, machoSpec{fat: true, slices: s})
	}
	genericCmd := func(size int) []byte {
		c := make([]byte, size)
		le.PutUint32(c[0:], 0x2)
		le.PutUint32(c[4:], uint32(size))
		return machoThinRaw(le, tARM64.cpu, 0, machoFileDylib, 1, c)
	}
	// rpathImage holds n valid rpaths, the last replaced by last when non-nil.
	rpathImage := func(n int, last []byte) []byte {
		var cmds []byte
		for i := 0; i < n; i++ {
			c := machoPathCmd(le, tLCRpath, "/r")
			if i == n-1 && last != nil {
				c = last
			}
			cmds = append(cmds, c...)
		}
		return machoThinRaw(le, tARM64.cpu, 0, machoFileDylib, uint32(n), cmds)
	}
	badName := machoPathCmd(le, tLCRpath, "/r") // name offset below the layout minimum
	le.PutUint32(badName[8:], 4)
	tiny := make([]byte, 8) // an 8-byte rpath command, below the 12-byte layout
	le.PutUint32(tiny[0:], tLCRpath)
	le.PutUint32(tiny[4:], 8)
	// The limits are the specified literals, not the production constants.
	rows := []struct {
		name      string
		ok, over  []byte
		overLimit int64 // > 0: the over file's reads past it fail
	}{
		{"fat arches", fatOf(32), fatOf(33), 0},
		{"command bytes", genericCmd(1 << 20), genericCmd(1<<20 + 8), 32},
		{"rpaths", rpathImage(64, nil), rpathImage(65, nil), 0},
		{"65th rpath malformed name", rpathImage(64, nil), rpathImage(65, badName), 0},
		{"65th rpath 8-byte command", rpathImage(64, nil), rpathImage(65, tiny), 0},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readBytes(tc.ok, tARM64, 1<<30); err != nil {
				t.Fatalf("at the limit: %v", err)
			}
			budget := int64(1 << 30)
			var r io.ReaderAt = bytes.NewReader(tc.over)
			if tc.overLimit > 0 {
				r = limitReader{r, tc.overLimit}
			}
			got, err := readMachOLoads(r, int64(len(tc.over)), tARM64, &budget)
			if !errors.Is(err, errSeatbeltLibraryBudget) {
				t.Fatalf("one over: err = %v, want errSeatbeltLibraryBudget", err)
			}
			if !isZeroLoads(got) {
				t.Fatal("non-zero result with error")
			}
		})
	}
	// Zero arches is a malformed file, not a work bound.
	b := machoFixture(t, machoSpec{fat: true, slices: []machoSlice{arm}})
	binary.BigEndian.PutUint32(b[4:], 0)
	if _, err := readBytes(b, tARM64, 1<<30); err == nil || errors.Is(err, errSeatbeltLibraryBudget) {
		t.Fatalf("zero arches: err = %v", err)
	}
}

func TestSeatbeltMachOBudget(t *testing.T) {
	b := machoFixture(t, machoSpec{slices: []machoSlice{{
		cpu: tARM64.cpu, fileType: machoFileDylib, loads: fourLoads(false), idName: "/id",
	}}})
	sizeofcmds := int64(binary.LittleEndian.Uint32(b[20:]))

	short := sizeofcmds - 1
	_, err := readMachOLoads(limitReader{bytes.NewReader(b), 32}, int64(len(b)), tARM64, &short)
	if !errors.Is(err, errSeatbeltLibraryBudget) {
		t.Fatalf("short budget: err = %v, want errSeatbeltLibraryBudget", err)
	}

	exact := sizeofcmds
	got, err := readMachOLoads(bytes.NewReader(b), int64(len(b)), tARM64, &exact)
	if err != nil || exact != 0 || len(got.libraries) != 4 {
		t.Fatalf("exact budget: err %v, left %d, %d libraries", err, exact, len(got.libraries))
	}

	// Malformed table after a successful reservation: not a budget error, charge kept.
	bad := machoThinRaw(binary.LittleEndian, tARM64.cpu, 0, machoFileDylib, 1, []byte{2, 0, 0, 0, 12, 0, 0, 0})
	left := int64(1000)
	_, err = readMachOLoads(bytes.NewReader(bad), int64(len(bad)), tARM64, &left)
	if err == nil || errors.Is(err, errSeatbeltLibraryBudget) {
		t.Fatalf("malformed table: err = %v", err)
	}
	if left != 1000-8 {
		t.Fatalf("charge not kept: left = %d, want %d", left, 1000-8)
	}

	if _, err := readMachOLoads(bytes.NewReader(b), int64(len(b)), tARM64, nil); err == nil {
		t.Fatal("nil budget accepted")
	}
}

// readerFunc adapts a function to io.ReaderAt.
type readerFunc func(p []byte, off int64) (int, error)

func (f readerFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

func TestSeatbeltMachOReadErrors(t *testing.T) {
	b := machoFixture(t, machoSpec{slices: []machoSlice{{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: fourLoads(false)}}})
	inner := bytes.NewReader(b)
	budget := func() *int64 { v := int64(1 << 20); return &v }

	// A full read that also reports io.EOF is a good read.
	eof := readerFunc(func(p []byte, off int64) (int, error) {
		n, _ := inner.ReadAt(p, off)
		return n, io.EOF
	})
	if _, err := readMachOLoads(eof, int64(len(b)), tARM64, budget()); err != nil {
		t.Fatalf("full read with EOF: %v", err)
	}

	// A full read that reports another error fails, keeping the cause.
	boom := errors.New("test: boom")
	full := readerFunc(func(p []byte, off int64) (int, error) {
		n, _ := inner.ReadAt(p, off)
		return n, boom
	})
	if got, err := readMachOLoads(full, int64(len(b)), tARM64, budget()); !errors.Is(err, boom) || !isZeroLoads(got) {
		t.Fatalf("full read with error: err = %v", err)
	}

	// A path inside the cause never reaches the message; errors.Is still matches.
	denied := errors.New("test: denied")
	pathErr := readerFunc(func(p []byte, off int64) (int, error) {
		return 0, &os.PathError{Op: "read", Path: "/secret/lib.dylib", Err: denied}
	})
	_, err := readMachOLoads(pathErr, int64(len(b)), tARM64, budget())
	if err == nil || strings.Contains(err.Error(), "/secret") || !errors.Is(err, denied) {
		t.Fatal("path-bearing read error: message leaked the path, lost the cause, or no error")
	}

	// A short read that reports io.EOF keeps io.EOF as the cause.
	short := readerFunc(func(p []byte, off int64) (int, error) { return 0, io.EOF })
	if _, err := readMachOLoads(short, int64(len(b)), tARM64, budget()); !errors.Is(err, io.EOF) {
		t.Fatal("short read with EOF lost its cause")
	}
}

func TestSeatbeltMachOFlags(t *testing.T) {
	read := func(s machoSlice) machoLoads {
		t.Helper()
		s.cpu, s.fileType = tARM64.cpu, machoFileDylib
		got, err := readBytes(machoFixture(t, machoSpec{slices: []machoSlice{s}}), tARM64, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := read(machoSlice{}); got.idDylibs != 0 || got.dyldEnvironment {
		t.Fatalf("empty: idDylibs %d, env %v", got.idDylibs, got.dyldEnvironment)
	}
	if got := read(machoSlice{idName: "/id", loads: []machoLoad{{cmd: tLCIDDylib, name: "/id2"}}}); got.idDylibs != 2 || len(got.libraries) != 0 {
		t.Fatalf("two ids: idDylibs %d, %d libraries", got.idDylibs, len(got.libraries))
	}
	if got := read(machoSlice{dyldEnv: "A=B"}); !got.dyldEnvironment {
		t.Fatal("dyld environment not flagged")
	}
	got := read(machoSlice{loads: []machoLoad{
		{cmd: tLCChainedFixups, name: "/no/fixups"},
		{cmd: tLCLazyLoad, name: "/no/lazy"},
		{cmd: tLCLoadDylib, name: "/yes"},
	}})
	sameStrings(t, "libraries", got.libraries, []string{"/yes"})
}

// recordReader logs every read as a half-open byte range.
type recordReader struct {
	r     io.ReaderAt
	reads [][2]int64
}

func (rr *recordReader) ReadAt(p []byte, off int64) (int, error) {
	rr.reads = append(rr.reads, [2]int64{off, off + int64(len(p))})
	return rr.r.ReadAt(p, off)
}

func TestSeatbeltMachOReadsOnlyHeaderAndCommands(t *testing.T) {
	le, be := binary.LittleEndian, binary.BigEndian
	junk := bytes.Repeat([]byte{0xAA}, 4096) // stands in for the symbol table
	arm := machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: fourLoads(false)}
	x86 := machoSlice{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib, idName: "/id", loads: fourLoads(false)}
	budget := func() *int64 { v := int64(1 << 20); return &v }

	check := func(label string, b []byte, allowed [][2]int64) {
		t.Helper()
		rr := &recordReader{r: bytes.NewReader(b)}
		got, err := readMachOLoads(rr, int64(len(b)), tARM64, budget())
		if err != nil || len(got.libraries) != 4 {
			t.Fatalf("%s: err %v, %d libraries", label, err, len(got.libraries))
		}
		if len(rr.reads) == 0 {
			t.Fatalf("%s: no reads recorded", label)
		}
		for _, rd := range rr.reads {
			inside := false
			for _, a := range allowed {
				if rd[0] >= a[0] && rd[1] <= a[1] {
					inside = true
				}
			}
			if !inside {
				t.Fatalf("%s: read [%d,%d) outside the table and the chosen header+commands", label, rd[0], rd[1])
			}
		}
	}

	thin := machoFixture(t, machoSpec{slices: []machoSlice{arm}})
	thinEnd := int64(32 + le.Uint32(thin[20:]))
	check("thin", append(thin, junk...), [][2]int64{{0, thinEnd}})

	// Fat: an unchosen x86 slice, padding, then the chosen arm64 slice with data after its commands inside its extent.
	b := machoFixture(t, machoSpec{fat: true, slices: []machoSlice{x86, arm}})
	armOff := int(be.Uint32(b[8+20+8:]))
	const pad = 104
	nb := append(append(append([]byte{}, b[:armOff]...), make([]byte, pad)...), b[armOff:]...)
	armOff += pad
	be.PutUint32(nb[8+20+8:], uint32(armOff))
	nb = append(nb, junk...)
	be.PutUint32(nb[8+20+12:], be.Uint32(nb[8+20+12:])+uint32(len(junk)))
	cmdsEnd := int64(armOff) + 32 + int64(le.Uint32(nb[armOff+20:]))
	if int64(len(nb)) <= cmdsEnd {
		t.Fatal("fixture has no data after the chosen commands")
	}
	check("fat", nb, [][2]int64{{0, 8 + 2*20}, {int64(armOff), cmdsEnd}})
}

func TestSeatbeltMachOHostArch(t *testing.T) {
	want := machoArch{}
	switch runtime.GOARCH {
	case "arm64":
		want = machoArch{cpu: 0x0100000c, subtype: 0}
	case "amd64":
		want = machoArch{cpu: 0x01000007, subtype: 3}
	}
	if got := hostMachOArch(); got != want {
		t.Fatalf("hostMachOArch() = %+v, want %+v", got, want)
	}
}
