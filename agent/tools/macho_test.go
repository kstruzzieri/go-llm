package tools

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"runtime"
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

func TestSeatbeltMachOThin(t *testing.T) {
	b := machoFixture(t, machoSpec{slices: []machoSlice{{
		cpu: tARM64.cpu, fileType: machoFileDylib, loads: fourLoads(false),
		rpaths: []string{"/r/one", "@loader_path/two"}, idName: "/id.dylib",
	}}})
	got, err := readBytes(b, tARM64, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := machoLoads{fileType: 6, libraries: fourNames, rpaths: []string{"/r/one", "@loader_path/two"}, idDylibs: 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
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
	if !reflect.DeepEqual(got.libraries, fourNames) {
		t.Fatalf("libraries = %v, want %v", got.libraries, fourNames)
	}
	// A 28-byte command cut off before its name: marker present, command 24 bytes.
	cmd := make([]byte, 24)
	binary.LittleEndian.PutUint32(cmd[0:], tLCLoadDylib)
	binary.LittleEndian.PutUint32(cmd[4:], 24)
	binary.LittleEndian.PutUint32(cmd[8:], 28)
	binary.LittleEndian.PutUint32(cmd[12:], tUseMarker)
	trunc := machoThinRaw(binary.LittleEndian, tARM64.cpu, 0, machoFileDylib, 1, cmd)
	if got, err := readBytes(trunc, tARM64, 1<<20); err == nil || !reflect.DeepEqual(got, machoLoads{}) {
		t.Fatalf("truncated use command: got %+v, err %v", got, err)
	}
}

func TestSeatbeltMachOFatChoosesPlainSlice(t *testing.T) {
	slices := []machoSlice{
		{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/x86/l.dylib"}}},
		{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/e/l.dylib"}}, rpaths: []string{"/e"}},
		{cpu: tARM64.cpu, subtype: 0, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/arm/l.dylib"}}, rpaths: []string{"/arm"}},
	}
	for _, fat64 := range []bool{false, true} {
		b := machoFixture(t, machoSpec{fat: !fat64, fat64: fat64, slices: slices})
		got, err := readBytes(b, tARM64, 1<<20)
		if err != nil {
			t.Fatalf("fat64=%v: %v", fat64, err)
		}
		if !reflect.DeepEqual(got.libraries, []string{"/arm/l.dylib"}) || !reflect.DeepEqual(got.rpaths, []string{"/arm"}) {
			t.Fatalf("fat64=%v: got %+v", fat64, got)
		}
	}
	// Capability bits on the subtype still count as plain.
	capSlices := []machoSlice{slices[1], slices[2]}
	capSlices[1].subtype = 0x80000000
	capSlices[1].innerSubtype = 0x80000000
	b := machoFixture(t, machoSpec{fat: true, slices: capSlices})
	got, err := readBytes(b, tARM64, 1<<20)
	if err != nil || !reflect.DeepEqual(got.libraries, []string{"/arm/l.dylib"}) {
		t.Fatalf("capability bits: got %+v, err %v", got, err)
	}
	// The x86_64 reader picks its own slice.
	b = machoFixture(t, machoSpec{fat: true, slices: slices})
	got, err = readBytes(b, tX8664, 1<<20)
	if err != nil || !reflect.DeepEqual(got.libraries, []string{"/x86/l.dylib"}) {
		t.Fatalf("x86_64: got %+v, err %v", got, err)
	}
}

func TestSeatbeltMachORejects(t *testing.T) {
	le := binary.LittleEndian
	armDylib := machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: []machoLoad{{cmd: tLCLoadDylib, name: "/l"}}}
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
	patch := func(b []byte, off int, v uint32) []byte { le.PutUint32(b[off:], v); return b }
	be := binary.BigEndian

	// ncmds / sizeofcmds rows: the reader must reject from the header alone.
	ncmdsTooMany := patch(thin(), 16, 1000)
	// One generic command filling a 1 MiB + 8 area: whole in the file, valid but for the cap.
	capped := raw(1, rawCmd(1<<20+8, []uint32{0x2, 1<<20 + 8}, 0, ""))
	pastEnd := patch(thin(), 20, uint32(len(thin())))
	// fat rows
	f1 := fat(false, armDylib)
	f1Misaligned := func() []byte { b := fat(false, armDylib); be.PutUint32(b[8+16:], 6); return b }()
	f1AlignHuge := func() []byte { b := fat(false, armDylib); be.PutUint32(b[8+16:], 16); return b }()
	f1TableEnd := func() []byte { b := fat(false, armDylib); be.PutUint32(b[4:], 30); return b }()
	overlap := func() []byte {
		b := fat(false, armDylib, machoSlice{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib, idName: "/id"})
		copy(b[8+20+8:8+20+12], b[8+8:8+12]) // second offset = first offset
		return b
	}()
	nested := func() []byte {
		b := fat(false, armDylib)
		off := int(be.Uint32(b[8+8:]))
		be.PutUint32(b[off:], 0xcafebabe)
		return b
	}()
	overflow64 := func() []byte {
		b := fat(true, armDylib)
		be.PutUint64(b[8+8:], 0xFFFFFFFFFFFFFFF0)
		be.PutUint64(b[8+16:], 0x20)
		return b
	}()
	many := make([]machoSlice, 33)
	for i := range many {
		many[i] = armDylib
		if i > 0 {
			many[i].cpu = tX8664.cpu
			many[i].subtype = 3
		}
	}
	feedface := thin()
	le.PutUint32(feedface[0:], 0xfeedface)
	badMagic := thin()
	le.PutUint32(badMagic[0:], 0)

	dylibCmd := func(cs int, nameoff uint32, marker uint32, name string) []byte {
		return rawCmd(cs, []uint32{tLCLoadDylib, uint32(cs), nameoff, marker}, int(nameoff), name)
	}
	rows := []struct {
		name  string
		file  []byte
		arch  machoArch
		limit int64 // > 0: reads past it fail
	}{
		{"empty", nil, tARM64, 0},
		{"bad magic", badMagic, tARM64, 0},
		{"32-bit", feedface, tARM64, 0},
		{"big-endian thin", machoFixture(t, machoSpec{bigEndian: true, slices: []machoSlice{armDylib}}), tARM64, 0},
		{"thin foreign cpu", thin(), tX8664, 0},
		{"thin arm64e", machoFixture(t, machoSpec{slices: []machoSlice{{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib}}}), tARM64, 0},
		{"arm64e-only fat", fat(false, machoSlice{cpu: tARM64.cpu, subtype: 2, fileType: machoFileDylib}), tARM64, 0},
		{"foreign-only fat", fat(false, machoSlice{cpu: tX8664.cpu, subtype: 3, fileType: machoFileDylib}), tARM64, 0},
		{"zero arch", thin(), machoArch{}, 0},
		{"sizeofcmds over 1 MiB", capped, tARM64, 32},
		{"sizeofcmds past end", pastEnd, tARM64, 32},
		{"ncmds over sizeofcmds/8", ncmdsTooMany, tARM64, 32},
		{"cmdsize not multiple of 8", raw(1, dylibCmd(28, 24, 2, "a")), tARM64, 0},
		{"dylib cmdsize below 24", raw(1, rawCmd(16, []uint32{tLCLoadDylib, 16}, 0, "")), tARM64, 0},
		{"rpath cmdsize below 12", raw(1, rawCmd(8, []uint32{tLCRpath, 8}, 0, "")), tARM64, 0},
		{"generic cmdsize below 8", raw(1, rawCmd(8, []uint32{0x2, 4}, 0, "")), tARM64, 0},
		{"cmdsize overruns sizeofcmds", raw(1, rawCmd(32, []uint32{0x2, 64}, 0, "")), tARM64, 0},
		{"commands leave trailing bytes", raw(1, rawCmd(16, []uint32{0x2, 8}, 0, "")), tARM64, 0},
		{"fewer commands than ncmds", raw(2, rawCmd(16, []uint32{0x2, 16}, 0, "")), tARM64, 0},
		{"dylib name offset below 24", raw(1, dylibCmd(32, 20, 2, "a")), tARM64, 0},
		{"use-command name offset below 28", raw(1, dylibCmd(40, 24, tUseMarker, "a")), tARM64, 0},
		{"dylib name offset at cmdsize", raw(1, dylibCmd(32, 32, 2, "")), tARM64, 0},
		{"dylib name without NUL", raw(1, dylibCmd(32, 24, 2, "AAAAAAAA")), tARM64, 0},
		{"rpath offset below 12", raw(1, rawCmd(16, []uint32{tLCRpath, 16, 8}, 12, "a")), tARM64, 0},
		{"rpath without NUL", raw(1, rawCmd(16, []uint32{tLCRpath, 16, 12}, 12, "AAAA")), tARM64, 0},
		{"more than 32 arches", fat(false, many...), tARM64, 0},
		{"fat table past end", f1TableEnd, tARM64, 0},
		{"slice past end", f1[:len(f1)-1], tARM64, 0},
		{"slices overlap", overlap, tARM64, 0},
		{"slice misaligned", f1Misaligned, tARM64, 0},
		{"align over 15", f1AlignHuge, tARM64, 0},
		{"nested fat", nested, tARM64, 0},
		{"inner cpu differs", fat(false, machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, innerCPU: tX8664.cpu}), tARM64, 0},
		{"inner subtype differs", fat(false, machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, innerSubtype: 2}), tARM64, 0},
		{"fat64 offset+size overflows", overflow64, tARM64, 0},
	}
	// Control: the unmodified inputs these rows start from are accepted.
	for _, ok := range [][]byte{thin(), f1} {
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
				t.Fatalf("accepted: %+v", got)
			}
			if errors.Is(err, errReadPastLimit) {
				t.Fatalf("read the command table before rejecting: %v", err)
			}
			if !reflect.DeepEqual(got, machoLoads{}) {
				t.Fatalf("non-zero result with error: %+v", got)
			}
		})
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
		t.Fatalf("exact budget: got %+v, err %v, left %d", got, err, exact)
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
		t.Fatalf("empty: %+v", got)
	}
	if got := read(machoSlice{idName: "/id", loads: []machoLoad{{cmd: tLCIDDylib, name: "/id2"}}}); got.idDylibs != 2 || len(got.libraries) != 0 {
		t.Fatalf("two ids: %+v", got)
	}
	if got := read(machoSlice{dyldEnv: "A=B"}); !got.dyldEnvironment {
		t.Fatalf("dyld environment not flagged: %+v", got)
	}
	got := read(machoSlice{loads: []machoLoad{
		{cmd: tLCChainedFixups, name: "/no/fixups"},
		{cmd: tLCLazyLoad, name: "/no/lazy"},
		{cmd: tLCLoadDylib, name: "/yes"},
	}})
	if !reflect.DeepEqual(got.libraries, []string{"/yes"}) {
		t.Fatalf("libraries = %v", got.libraries)
	}
}

func TestSeatbeltMachOReadsOnlyHeaderAndCommands(t *testing.T) {
	junk := bytes.Repeat([]byte{0xAA}, 4096) // stands in for the symbol table
	s := machoSlice{cpu: tARM64.cpu, fileType: machoFileDylib, idName: "/id", loads: fourLoads(false)}

	thin := machoFixture(t, machoSpec{slices: []machoSlice{s}})
	thinLen := int64(len(thin))
	thin = append(thin, junk...)
	got, err := readMachOLoads(limitReader{bytes.NewReader(thin), thinLen}, int64(len(thin)), tARM64, ptr(int64(1<<20)))
	if err != nil || len(got.libraries) != 4 {
		t.Fatalf("thin: got %+v, err %v", got, err)
	}

	fat := machoFixture(t, machoSpec{fat: true, slices: []machoSlice{s}})
	fatLen := int64(len(fat))
	fat = append(fat, junk...)
	got, err = readMachOLoads(limitReader{bytes.NewReader(fat), fatLen}, int64(len(fat)), tARM64, ptr(int64(1<<20)))
	if err != nil || len(got.libraries) != 4 {
		t.Fatalf("fat: got %+v, err %v", got, err)
	}
}

func ptr[T any](v T) *T { return &v }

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
