package tools

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
)

// Mach-O file types the library walk cares about.
const (
	machoFileExecute uint32 = 2
	machoFileDylib   uint32 = 6
)

const (
	// machoMaxCommandBytes caps one image's load-command area.
	machoMaxCommandBytes = 1 << 20
	// machoMaxFatArches caps a fat file's table.
	machoMaxFatArches = 32

	machoHeaderSize  = 32
	machoMagic64     = 0xfeedfacf
	machoFatMagic    = 0xcafebabe
	machoFatMagic64  = 0xcafebabf
	machoUseMarker   = 0x1a741800
	machoCapMask     = 0xff000000
	machoMaxFatAlign = 15

	machoLCLoadDylib       = 0xc
	machoLCIDDylib         = 0xd
	machoLCLoadWeakDylib   = 0x80000018
	machoLCReexportDylib   = 0x8000001f
	machoLCLoadUpwardDylib = 0x80000023
	machoLCRpath           = 0x8000001c
	machoLCDyldEnvironment = 0x27
)

// errSeatbeltLibraryBudget reports that a library walk went over a work bound.
// It is internal and never shown to anyone.
var errSeatbeltLibraryBudget = errors.New("tools: seatbelt library walk over budget")

// machoLoads is what the library walk needs from one Mach-O image: its file
// type, its dependency names and its run-path entries (both in command order,
// from the one chosen slice), how many LC_ID_DYLIB commands it has, and
// whether it carries LC_DYLD_ENVIRONMENT.
type machoLoads struct {
	fileType        uint32
	libraries       []string
	rpaths          []string
	idDylibs        int
	dyldEnvironment bool
}

// machoArch is a CPU type and plain subtype to look for in a Mach-O file.
type machoArch struct{ cpu, subtype uint32 }

// hostMachOArch returns the plain slice this process's CPU runs: arm64 or
// x86_64 with their "all" subtypes. Any other architecture is the zero value,
// which readMachOLoads refuses.
func hostMachOArch() machoArch {
	switch runtime.GOARCH {
	case "arm64":
		return machoArch{cpu: 0x0100000c, subtype: 0}
	case "amd64":
		return machoArch{cpu: 0x01000007, subtype: 3}
	}
	return machoArch{}
}

func machoBad(msg string) error { return fmt.Errorf("tools: mach-o: %s", msg) }

// machoReadFull fills p from r at off, or fails.
func machoReadFull(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("tools: mach-o: read: %w", err)
}

// readMachOLoads reads one image's load commands from the file r of the given
// size, choosing the slice for arch (a thin file must match it; a fat file
// must hold exactly one level of thin images). It reads the fat table, the
// chosen header and sizeofcmds bytes, nothing else. After validating the
// header and before reading the command table it takes sizeofcmds from
// *budget, returning errSeatbeltLibraryBudget if that would go negative; a
// parse that fails afterwards keeps the charge. Any failure returns the zero
// machoLoads.
func readMachOLoads(r io.ReaderAt, size int64, arch machoArch, budget *int64) (machoLoads, error) {
	if arch == (machoArch{}) {
		return machoLoads{}, machoBad("no architecture")
	}
	if budget == nil {
		return machoLoads{}, machoBad("no budget")
	}
	if size < machoHeaderSize {
		return machoLoads{}, machoBad("short file")
	}
	var head [8]byte
	if err := machoReadFull(r, head[:], 0); err != nil {
		return machoLoads{}, err
	}
	switch binary.BigEndian.Uint32(head[0:]) {
	case machoFatMagic, machoFatMagic64:
		return readFatSlice(r, uint64(size), arch, budget, binary.BigEndian.Uint32(head[0:]) == machoFatMagic64, binary.BigEndian.Uint32(head[4:]))
	}
	return parseThin(io.NewSectionReader(r, 0, size), func(cpu, sub uint32) bool {
		return cpu == arch.cpu && sub&^machoCapMask == arch.subtype
	}, budget)
}

type machoFatEntry struct {
	cpu, subtype uint32
	offset, size uint64
}

// readFatSlice validates every entry of a fat table, picks the plain slice for
// arch and parses it as a thin image whose header must match its entry.
func readFatSlice(r io.ReaderAt, size uint64, arch machoArch, budget *int64, fat64 bool, n uint32) (machoLoads, error) {
	if n == 0 || n > machoMaxFatArches {
		return machoLoads{}, machoBad("fat arch count")
	}
	entSize := uint64(20)
	if fat64 {
		entSize = 32
	}
	if 8+uint64(n)*entSize > size {
		return machoLoads{}, machoBad("fat table past end")
	}
	table := make([]byte, uint64(n)*entSize)
	if err := machoReadFull(r, table, 8); err != nil {
		return machoLoads{}, err
	}
	be := binary.BigEndian
	entries := make([]machoFatEntry, n)
	for i := range entries {
		e := table[uint64(i)*entSize:]
		var align uint32
		ent := machoFatEntry{cpu: be.Uint32(e[0:]), subtype: be.Uint32(e[4:])}
		if fat64 {
			ent.offset, ent.size, align = be.Uint64(e[8:]), be.Uint64(e[16:]), be.Uint32(e[24:])
		} else {
			ent.offset, ent.size, align = uint64(be.Uint32(e[8:])), uint64(be.Uint32(e[12:])), be.Uint32(e[16:])
		}
		end := ent.offset + ent.size
		if end < ent.offset || end > size || ent.size < machoHeaderSize {
			return machoLoads{}, machoBad("fat slice out of file")
		}
		if align > machoMaxFatAlign || ent.offset%(1<<align) != 0 {
			return machoLoads{}, machoBad("fat slice alignment")
		}
		for _, o := range entries[:i] {
			if ent.offset < o.offset+o.size && o.offset < end {
				return machoLoads{}, machoBad("fat slices overlap")
			}
		}
		entries[i] = ent
	}
	for _, ent := range entries {
		if ent.cpu != arch.cpu || ent.subtype&^machoCapMask != arch.subtype {
			continue
		}
		return parseThin(io.NewSectionReader(r, int64(ent.offset), int64(ent.size)), func(cpu, sub uint32) bool {
			return cpu == ent.cpu && sub == ent.subtype
		}, budget)
	}
	return machoLoads{}, machoBad("no slice for this CPU")
}

// machoMinCommand is the smallest cmdsize a command may have.
func machoMinCommand(cmd uint32) uint64 {
	switch cmd {
	case machoLCLoadDylib, machoLCIDDylib, machoLCLoadWeakDylib, machoLCReexportDylib, machoLCLoadUpwardDylib:
		return 24
	case machoLCRpath:
		return 12
	}
	return 8
}

// machoName reads the NUL-terminated name at the command's offset field,
// which must lie at or past min and inside the command.
func machoName(body []byte, min uint32) (string, error) {
	off := binary.LittleEndian.Uint32(body[8:])
	if off < min || uint64(off) >= uint64(len(body)) {
		return "", machoBad("name offset")
	}
	end := bytes.IndexByte(body[off:], 0)
	if end < 0 {
		return "", machoBad("name not terminated")
	}
	return string(body[off : int(off)+end]), nil
}

// parseThin parses a little-endian 64-bit image occupying all of sr. match
// accepts the header's CPU type and subtype.
func parseThin(sr *io.SectionReader, match func(cpu, sub uint32) bool, budget *int64) (machoLoads, error) {
	le := binary.LittleEndian
	var hdr [machoHeaderSize]byte
	if sr.Size() < machoHeaderSize {
		return machoLoads{}, machoBad("short image")
	}
	if err := machoReadFull(sr, hdr[:], 0); err != nil {
		return machoLoads{}, err
	}
	if le.Uint32(hdr[0:]) != machoMagic64 {
		return machoLoads{}, machoBad("not a 64-bit little-endian image")
	}
	if !match(le.Uint32(hdr[4:]), le.Uint32(hdr[8:])) {
		return machoLoads{}, machoBad("image CPU")
	}
	fileType, ncmds, sizeofcmds := le.Uint32(hdr[12:]), le.Uint32(hdr[16:]), le.Uint32(hdr[20:])
	if sizeofcmds > machoMaxCommandBytes {
		return machoLoads{}, machoBad("load commands too large")
	}
	if uint64(machoHeaderSize)+uint64(sizeofcmds) > uint64(sr.Size()) {
		return machoLoads{}, machoBad("load commands past end")
	}
	if uint64(ncmds) > uint64(sizeofcmds)/8 {
		return machoLoads{}, machoBad("too many load commands")
	}
	if *budget < int64(sizeofcmds) {
		return machoLoads{}, errSeatbeltLibraryBudget
	}
	*budget -= int64(sizeofcmds)

	cmds := make([]byte, sizeofcmds)
	if err := machoReadFull(sr, cmds, machoHeaderSize); err != nil {
		return machoLoads{}, err
	}
	out := machoLoads{fileType: fileType}
	total, off := uint64(len(cmds)), uint64(0)
	for i := uint32(0); i < ncmds; i++ {
		if total-off < 8 {
			return machoLoads{}, machoBad("load command past end")
		}
		cmd, cs := le.Uint32(cmds[off:]), uint64(le.Uint32(cmds[off+4:]))
		if cs%8 != 0 || cs < machoMinCommand(cmd) || cs > total-off {
			return machoLoads{}, machoBad("load command size")
		}
		body := cmds[off : off+cs]
		switch cmd {
		case machoLCLoadDylib, machoLCIDDylib, machoLCLoadWeakDylib, machoLCReexportDylib, machoLCLoadUpwardDylib:
			min := uint32(24)
			if le.Uint32(body[12:]) == machoUseMarker {
				min = 28
			}
			name, err := machoName(body, min)
			if err != nil {
				return machoLoads{}, err
			}
			if cmd == machoLCIDDylib {
				out.idDylibs++
			} else {
				out.libraries = append(out.libraries, name)
			}
		case machoLCRpath:
			name, err := machoName(body, 12)
			if err != nil {
				return machoLoads{}, err
			}
			out.rpaths = append(out.rpaths, name)
		case machoLCDyldEnvironment:
			out.dyldEnvironment = true
		}
		off += cs
	}
	if off != total {
		return machoLoads{}, machoBad("load commands do not fill their area")
	}
	return out, nil
}
