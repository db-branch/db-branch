package elfcheck_test

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/elfcheck"
)

type symDef struct {
	name    string
	defined bool
	weak    bool
}

// buildELFWithSyms constructs a minimal ELF64 little-endian shared object or
// executable containing the specified dynamic symbols in .dynsym.
func buildELFWithSyms(t *testing.T, typ elf.Type, needed []string, syms []symDef) []byte {
	t.Helper()
	le := binary.LittleEndian

	shstr := []byte{0}
	addShstr := func(name string) uint32 {
		off := uint32(len(shstr))
		shstr = append(shstr, []byte(name)...)
		shstr = append(shstr, 0)
		return off
	}
	dynstr := []byte{0}
	addDynstr := func(s string) uint32 {
		off := uint32(len(dynstr))
		dynstr = append(dynstr, []byte(s)...)
		dynstr = append(dynstr, 0)
		return off
	}

	var dyns []struct {
		tag int64
		val uint64
	}
	for _, lib := range needed {
		dyns = append(dyns, struct {
			tag int64
			val uint64
		}{int64(elf.DT_NEEDED), uint64(addDynstr(lib))})
	}
	dyns = append(dyns, struct {
		tag int64
		val uint64
	}{int64(elf.DT_NULL), 0})

	var dynamicBuf bytes.Buffer
	for _, d := range dyns {
		_ = binary.Write(&dynamicBuf, le, d.tag)
		_ = binary.Write(&dynamicBuf, le, d.val)
	}

	var dynsymBuf bytes.Buffer
	dynsymBuf.Write(make([]byte, 24)) // STN_UNDEF
	for _, s := range syms {
		bind := elf.STB_GLOBAL
		if s.weak {
			bind = elf.STB_WEAK
		}
		shndx := uint16(elf.SHN_UNDEF)
		val := uint64(0)
		if s.defined {
			shndx = 1 // .text
			val = 0x1000
		}
		sym := elf.Sym64{
			Name:  addDynstr(s.name),
			Info:  byte(bind<<4) | byte(elf.STT_FUNC),
			Shndx: shndx,
			Value: val,
			Size:  16,
		}
		_ = binary.Write(&dynsymBuf, le, sym)
	}

	type secDef struct {
		nameOff uint32
		typ     elf.SectionType
		flags   elf.SectionFlag
		data    []byte
		link    uint32
		entsize uint64
	}
	// Indices: 0: null, 1: .text, 2: .dynstr, 3: .dynsym, 4: .dynamic, 5: .shstrtab
	secs := []secDef{
		{},
		{nameOff: addShstr(".text"), typ: elf.SHT_PROGBITS, flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, data: []byte{0xc3}},
		{nameOff: addShstr(".dynstr"), typ: elf.SHT_STRTAB, flags: elf.SHF_ALLOC, data: dynstr},
		{nameOff: addShstr(".dynsym"), typ: elf.SHT_DYNSYM, flags: elf.SHF_ALLOC, data: dynsymBuf.Bytes(), link: 2, entsize: 24},
		{nameOff: addShstr(".dynamic"), typ: elf.SHT_DYNAMIC, flags: elf.SHF_ALLOC, data: dynamicBuf.Bytes(), link: 2, entsize: 16},
	}
	shstrOff := addShstr(".shstrtab")
	secs = append(secs, secDef{nameOff: shstrOff, typ: elf.SHT_STRTAB, data: shstr})

	ehdrSize := uint64(64)
	offset := ehdrSize
	offsets := make([]uint64, len(secs))
	for i := 1; i < len(secs); i++ {
		offsets[i] = offset
		offset += uint64(len(secs[i].data))
	}
	shoff := offset

	var out bytes.Buffer
	ehdr := elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(typ),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shoff,
		Ehsize:    64,
		Shentsize: 64,
		Shnum:     uint16(len(secs)),
		Shstrndx:  uint16(len(secs) - 1),
	}
	_ = binary.Write(&out, le, ehdr)
	for i := 1; i < len(secs); i++ {
		out.Write(secs[i].data)
	}
	for i, sc := range secs {
		sh := elf.Section64{
			Name:      sc.nameOff,
			Type:      uint32(sc.typ),
			Flags:     uint64(sc.flags),
			Off:       offsets[i],
			Size:      uint64(len(sc.data)),
			Link:      sc.link,
			Addralign: 8,
			Entsize:   sc.entsize,
		}
		_ = binary.Write(&out, le, sh)
	}
	return out.Bytes()
}

func TestCheckDir_拡張SOのサーバー未定義シンボルとスキップ対象を検査する(t *testing.T) {
	rtDir := t.TempDir()
	binDir := filepath.Join(rtDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srvBin := filepath.Join(binDir, "postgres")
	if err := os.WriteFile(srvBin, buildELFWithSyms(t, elf.ET_EXEC, nil, []symDef{
		{name: "palloc", defined: true},
	}), 0o755); err != nil {
		t.Fatal(err)
	}

	extStaging := t.TempDir()
	extLib := filepath.Join(extStaging, "usr/lib/postgresql/18/lib")
	if err := os.MkdirAll(extLib, 0o755); err != nil {
		t.Fatal(err)
	}
	hostLibDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostLibDir, "libgeos.so.3.15.1"), buildELFWithSyms(t, elf.ET_DYN, nil, []symDef{
		{name: "GEOSInternal", defined: true},
	}), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostLibDir, "libgeos_c.so.1"), buildELFWithSyms(t, elf.ET_DYN, []string{"libgeos.so.3.15.1"}, []symDef{
		{name: "GEOSversion", defined: true},
	}), 0o755); err != nil {
		t.Fatal(err)
	}

	host := elfcheck.Host{
		Arch:       "amd64",
		Distro:     "ubuntu-24.04",
		SearchDirs: []string{hostLibDir},
	}

	// 1. Symbols satisfied by bin/postgres + transitive DT_NEEDED + weak ignored, plus skipped postgis_raster-3.so.
	if err := os.WriteFile(filepath.Join(extLib, "postgis-3.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libgeos_c.so.1"}, []symDef{
		{name: "palloc", defined: false},
		{name: "GEOSversion", defined: false},
		{name: "GEOSInternal", defined: false},
		{name: "__gmon_start__", defined: false, weak: true},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extLib, "postgis_raster-3.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libgdal.so.39"}, nil), 0o644); err != nil {
		t.Fatal(err)
	}

	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}
	opts := elfcheck.Options{
		Node:         "node1",
		SkipNames:    elfcheck.EngineSkipNames(domain.Postgres),
		ServerBinary: srvBin,
	}
	if err := elfcheck.CheckDir(ref, extStaging, host, opts); err != nil {
		t.Fatalf("expected CheckDir to pass when symbols match, got %v", err)
	}

	// 2. Missing PostgreSQL symbol (e.g. heap_datum_check on 18.6) -> CompatMissingSymbol failure.
	if err := os.WriteFile(filepath.Join(extLib, "postgis-3.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libgeos_c.so.1"}, []symDef{
		{name: "heap_datum_check", defined: false},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	err := elfcheck.CheckDir(ref, extStaging, host, opts)
	var incompat *domain.RuntimeIncompatibleError
	if !errors.As(err, &incompat) {
		t.Fatalf("expected RuntimeIncompatibleError, got %v", err)
	}
	if len(incompat.Issues) != 1 || incompat.Issues[0].Kind != domain.CompatMissingSymbol || incompat.Issues[0].Required != "heap_datum_check" {
		t.Fatalf("unexpected issues: %+v", incompat.Issues)
	}
	if !strings.Contains(err.Error(), "heap_datum_check") {
		t.Fatalf("error string missing symbol: %v", err)
	}

	// 3. Missing ServerBinary returns error.
	badOpts := opts
	badOpts.ServerBinary = filepath.Join(t.TempDir(), "nonexistent")
	if err := elfcheck.CheckDir(ref, extStaging, host, badOpts); err == nil {
		t.Fatal("expected error for nonexistent ServerBinary")
	}

	// 4. CacheLibs + SearchDirs transitive resolution and cache hits succeed; missing prefix library hint fails with hint.
	searchLibDir := t.TempDir()
	searchLib := filepath.Join(searchLibDir, "libleaf.so.1")
	if err := os.WriteFile(searchLib, buildELFWithSyms(t, elf.ET_DYN, nil, []symDef{{name: "leafSym", defined: true}}), 0o755); err != nil {
		t.Fatal(err)
	}
	host.SearchDirs = []string{searchLibDir}
	cachedLibDir := t.TempDir()
	cachedLib := filepath.Join(cachedLibDir, "libcached.so.1")
	if err := os.WriteFile(cachedLib, buildELFWithSyms(t, elf.ET_DYN, []string{"libleaf.so.1"}, []symDef{{name: "cachedSym", defined: true}}), 0o755); err != nil {
		t.Fatal(err)
	}
	host.CacheLibs = map[string][]string{"libcached.so.1": {cachedLib}}
	if err := os.WriteFile(filepath.Join(extLib, "postgis-3.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libcached.so.1"}, []symDef{
		{name: "cachedSym", defined: false},
		{name: "leafSym", defined: false},
		{name: "optWeakSym", defined: false, weak: true},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extLib, "vector2.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libcached.so.1", cachedLib}, []symDef{{name: "cachedSym", defined: false}}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := elfcheck.CheckDir(ref, extStaging, host, opts); err != nil {
		t.Fatalf("expected CacheLibs/SearchDirs transitive symbols to pass, got %v", err)
	}
	_ = os.Remove(filepath.Join(extLib, "vector2.so"))
	if err := os.WriteFile(filepath.Join(extLib, "postgis-3.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libproj.so.25"}, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	// 5. ServerBinary DT_NEEDED transitive symbols (e.g. libm.so.6 linked by postgres) satisfy extension undefined symbols.
	mDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mDir, "libmathfake.so.6"), buildELFWithSyms(t, elf.ET_DYN, nil, []symDef{{name: "acos", defined: true}, {name: "sqrt", defined: true}}), 0o755); err != nil {
		t.Fatal(err)
	}
	srvWithMath := filepath.Join(t.TempDir(), "postgres-with-math")
	if err := os.WriteFile(srvWithMath, buildELFWithSyms(t, elf.ET_EXEC, []string{"libmathfake.so.6"}, []symDef{{name: "MemoryContextAlloc", defined: true}}), 0o755); err != nil {
		t.Fatal(err)
	}
	hostMath := elfcheck.Host{Arch: "amd64", Distro: "ubuntu-24.04", SearchDirs: []string{mDir}}
	mathExtStaging := t.TempDir()
	mathExtLib := filepath.Join(mathExtStaging, "usr", "lib", "postgresql", "18", "lib")
	_ = os.MkdirAll(mathExtLib, 0o755)
	if err := os.WriteFile(filepath.Join(mathExtLib, "vector.so"), buildELFWithSyms(t, elf.ET_DYN, nil, []symDef{{name: "acos", defined: false}, {name: "sqrt", defined: false}}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := elfcheck.CheckDir(ref, mathExtStaging, hostMath, elfcheck.Options{ServerBinary: srvWithMath}); err != nil {
		t.Fatalf("expected ServerBinary DT_NEEDED symbols to satisfy vector.so, got %v", err)
	}

	err = elfcheck.CheckDir(ref, extStaging, host, opts)
	if !errors.As(err, &incompat) || len(incompat.Issues) == 0 || !strings.Contains(incompat.Issues[0].Hint, "libproj25") {
		t.Fatalf("expected libproj25 hint, got %v", err)
	}
}
