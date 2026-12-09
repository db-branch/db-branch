package elfcheck_test

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/elfcheck"
)

type elfSpec struct {
	typ     elf.Type
	machine elf.Machine
	needed  []string
	runpath string
	rpath   string
	verneed map[string][]string // lib -> []version
	verdef  []string            // version definitions (index 0 is soname)
}

// buildELF constructs a minimal valid ELF64 little-endian object that Go's
// debug/elf package parses for Machine, DynString(DT_NEEDED/DT_RPATH/DT_RUNPATH),
// DynamicVersionNeeds, and DynamicVersions.
func buildELF(t *testing.T, spec elfSpec) []byte {
	t.Helper()
	if spec.typ == 0 {
		spec.typ = elf.ET_DYN
	}
	if spec.machine == 0 {
		spec.machine = elf.EM_X86_64
	}
	le := binary.LittleEndian

	// String tables: .shstrtab and .dynstr
	shstr := []byte{0}
	addShstr := func(name string) uint32 {
		off := uint32(len(shstr))
		shstr = append(shstr, []byte(name)...)
		shstr = append(shstr, 0)
		return off
	}
	dynstr := []byte{0}
	dynstrOff := map[string]uint32{}
	addDynstr := func(s string) uint32 {
		if off, ok := dynstrOff[s]; ok {
			return off
		}
		off := uint32(len(dynstr))
		dynstr = append(dynstr, []byte(s)...)
		dynstr = append(dynstr, 0)
		dynstrOff[s] = off
		return off
	}

	// Build .dynamic entries.
	type dynEnt struct {
		tag int64
		val uint64
	}
	var dyns []dynEnt
	for _, lib := range spec.needed {
		dyns = append(dyns, dynEnt{int64(elf.DT_NEEDED), uint64(addDynstr(lib))})
	}
	if spec.runpath != "" {
		dyns = append(dyns, dynEnt{int64(elf.DT_RUNPATH), uint64(addDynstr(spec.runpath))})
	}
	if spec.rpath != "" {
		dyns = append(dyns, dynEnt{int64(elf.DT_RPATH), uint64(addDynstr(spec.rpath))})
	}
	dyns = append(dyns, dynEnt{int64(elf.DT_NULL), 0})

	var dynamicBuf bytes.Buffer
	for _, d := range dyns {
		_ = binary.Write(&dynamicBuf, le, d.tag)
		_ = binary.Write(&dynamicBuf, le, d.val)
	}

	// Minimal .dynsym (1 null symbol, 24 bytes) and optional version sections.
	dynsym := make([]byte, 24)
	hasVer := len(spec.verneed) > 0 || len(spec.verdef) > 0
	var versymBuf, verneedBuf, verdefBuf bytes.Buffer
	if hasVer {
		_ = binary.Write(&versymBuf, le, uint16(0)) // matches 1 null symbol in .dynsym
	}
	if len(spec.verneed) > 0 {
		// Deterministic order: iterate libs in sorted order? Map order doesn't matter for parsing,
		// but let's write each verneed entry sequentially.
		libs := make([]string, 0, len(spec.verneed))
		for k := range spec.verneed {
			libs = append(libs, k)
		}
		// Sort for deterministic test binaries.
		for i := 0; i < len(libs); i++ {
			for j := i + 1; j < len(libs); j++ {
				if libs[j] < libs[i] {
					libs[i], libs[j] = libs[j], libs[i]
				}
			}
		}
		ndx := uint16(2)
		for li, lib := range libs {
			deps := spec.verneed[lib]
			entryBytes := 16 + len(deps)*16
			nextEntry := uint32(0)
			if li+1 < len(libs) {
				nextEntry = uint32(entryBytes)
			}
			// Elf64_Verneed (16 bytes)
			_ = binary.Write(&verneedBuf, le, uint16(1))            // vn_version
			_ = binary.Write(&verneedBuf, le, uint16(len(deps)))    // vn_cnt
			_ = binary.Write(&verneedBuf, le, addDynstr(lib))       // vn_file
			_ = binary.Write(&verneedBuf, le, uint32(16))           // vn_aux
			_ = binary.Write(&verneedBuf, le, nextEntry)            // vn_next
			for di, dep := range deps {
				nextAux := uint32(0)
				if di+1 < len(deps) {
					nextAux = 16
				}
				// Elf64_Vernaux (16 bytes)
				_ = binary.Write(&verneedBuf, le, uint32(0))          // vna_hash
				_ = binary.Write(&verneedBuf, le, uint16(0))          // vna_flags
				_ = binary.Write(&verneedBuf, le, ndx)                // vna_other
				_ = binary.Write(&verneedBuf, le, addDynstr(dep))     // vna_name
				_ = binary.Write(&verneedBuf, le, nextAux)            // vna_next
				ndx++
			}
		}
	}
	if len(spec.verdef) > 0 {
		for vi, ver := range spec.verdef {
			nextDef := uint32(0)
			if vi+1 < len(spec.verdef) {
				nextDef = 28 // 20 (Verdef) + 8 (Verdaux)
			}
			flags := uint16(0)
			if vi == 0 {
				flags = uint16(elf.VER_FLG_BASE)
			}
			// Elf64_Verdef (20 bytes)
			_ = binary.Write(&verdefBuf, le, uint16(1))             // vd_version
			_ = binary.Write(&verdefBuf, le, flags)                 // vd_flags
			_ = binary.Write(&verdefBuf, le, uint16(vi+1))          // vd_ndx
			_ = binary.Write(&verdefBuf, le, uint16(1))             // vd_cnt
			_ = binary.Write(&verdefBuf, le, uint32(0))             // vd_hash
			_ = binary.Write(&verdefBuf, le, uint32(20))            // vd_aux
			_ = binary.Write(&verdefBuf, le, nextDef)               // vd_next
			// Elf64_Verdaux (8 bytes)
			_ = binary.Write(&verdefBuf, le, addDynstr(ver))        // vda_name
			_ = binary.Write(&verdefBuf, le, uint32(0))             // vda_next
		}
	}

	// Build section headers and data.
	type sec struct {
		hdr  elf.Section64
		data []byte
	}
	var secs []sec
	// Section 0: SHT_NULL
	secs = append(secs, sec{})
	// 1: .dynstr
	dynstrIdx := uint32(len(secs))
	secs = append(secs, sec{
		hdr:  elf.Section64{Name: addShstr(".dynstr"), Type: uint32(elf.SHT_STRTAB), Addralign: 1},
		data: dynstr,
	})
	// 2: .dynsym
	dynsymIdx := uint32(len(secs))
	secs = append(secs, sec{
		hdr:  elf.Section64{Name: addShstr(".dynsym"), Type: uint32(elf.SHT_DYNSYM), Link: dynstrIdx, Entsize: 24, Addralign: 8},
		data: dynsym,
	})
	// 3: .dynamic
	secs = append(secs, sec{
		hdr:  elf.Section64{Name: addShstr(".dynamic"), Type: uint32(elf.SHT_DYNAMIC), Link: dynstrIdx, Entsize: 16, Addralign: 8},
		data: dynamicBuf.Bytes(),
	})
	if hasVer {
		// .gnu.version
		secs = append(secs, sec{
			hdr:  elf.Section64{Name: addShstr(".gnu.version"), Type: uint32(elf.SHT_GNU_VERSYM), Link: dynsymIdx, Entsize: 2, Addralign: 2},
			data: versymBuf.Bytes(),
		})
	}
	if verneedBuf.Len() > 0 {
		secs = append(secs, sec{
			hdr:  elf.Section64{Name: addShstr(".gnu.version_r"), Type: uint32(elf.SHT_GNU_VERNEED), Link: dynstrIdx, Info: uint32(len(spec.verneed)), Addralign: 4},
			data: verneedBuf.Bytes(),
		})
	}
	if verdefBuf.Len() > 0 {
		secs = append(secs, sec{
			hdr:  elf.Section64{Name: addShstr(".gnu.version_d"), Type: uint32(elf.SHT_GNU_VERDEF), Link: dynstrIdx, Info: uint32(len(spec.verdef)), Addralign: 4},
			data: verdefBuf.Bytes(),
		})
	}
	shstrIdx := uint16(len(secs))
	shstrName := addShstr(".shstrtab")
	secs = append(secs, sec{
		hdr:  elf.Section64{Name: shstrName, Type: uint32(elf.SHT_STRTAB), Addralign: 1},
		data: shstr,
	})

	// Layout: ELF64 header (64 bytes) -> section payloads -> section headers.
	var out bytes.Buffer
	out.Write(make([]byte, 64))
	for i := 1; i < len(secs); i++ {
		for out.Len()%8 != 0 {
			out.WriteByte(0)
		}
		secs[i].hdr.Off = uint64(out.Len())
		secs[i].hdr.Size = uint64(len(secs[i].data))
		out.Write(secs[i].data)
	}
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	shoff := uint64(out.Len())
	for _, s := range secs {
		_ = binary.Write(&out, le, s.hdr)
	}

	ehdr := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{
			0x7f, 'E', 'L', 'F',
			byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT),
		},
		Type:      uint16(spec.typ),
		Machine:   uint16(spec.machine),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shoff,
		Ehsize:    64,
		Shentsize: 64,
		Shnum:     uint16(len(secs)),
		Shstrndx:  shstrIdx,
	}
	var hdrBuf bytes.Buffer
	_ = binary.Write(&hdrBuf, le, ehdr)
	raw := out.Bytes()
	copy(raw[:64], hdrBuf.Bytes())
	return raw
}

func writeELF(t *testing.T, path string, spec elfSpec) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buildELF(t, spec), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCheckDir_GLIBCと共有ライブラリがホストに合う場合は通る(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{verdef: []string{"libc.so.6", "GLIBC_2.2.5", "GLIBC_2.34", "GLIBC_2.39"}})
	writeELF(t, filepath.Join(sys, "libstdc++.so.6"), elfSpec{verdef: []string{"libstdc++.so.6", "GLIBCXX_3.4", "GLIBCXX_3.4.30", "CXXABI_1.3", "CXXABI_1.3.13"}})
	writeELF(t, filepath.Join(sys, "libssl.so.3"), elfSpec{})

	writeELF(t, filepath.Join(rt, "bin", "mysqld"), elfSpec{
		needed:  []string{"libc.so.6", "libstdc++.so.6", "libssl.so.3", "libabsl_base.so"},
		runpath: "$ORIGIN/../lib/private",
		verneed: map[string][]string{
			"libc.so.6":      {"GLIBC_2.2.5", "GLIBC_2.28"},
			"libstdc++.so.6": {"GLIBCXX_3.4.19", "CXXABI_1.3.11"},
		},
	})
	writeELF(t, filepath.Join(rt, "lib", "private", "libabsl_base.so"), elfSpec{
		needed:  []string{"libc.so.6"},
		runpath: "$ORIGIN",
	})

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-24.04",
		MaxVersions: map[string]string{"GLIBC": "2.39", "GLIBCXX": "3.4.30", "CXXABI": "1.3.13"},
		DefinedVers: map[string]bool{"GLIBC_2.39": true, "GLIBCXX_3.4.30": true, "CXXABI_1.3.13": true},
		SearchDirs:  []string{sys},
	}

	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, rt, host, elfcheck.Options{})
	if err != nil {
		t.Fatalf("CheckDir unexpected error: %v", err)
	}
}

func TestCheckDir_GLIBCやlibstdcが古いと理由付きで止まる(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{})
	writeELF(t, filepath.Join(sys, "libstdc++.so.6"), elfSpec{})

	writeELF(t, filepath.Join(rt, "bin", "mysqld"), elfSpec{
		needed: []string{"libc.so.6", "libstdc++.so.6"},
		verneed: map[string][]string{
			"libc.so.6":      {"GLIBC_2.2.5", "GLIBC_2.28", "GLIBC_2.34"},
			"libstdc++.so.6": {"GLIBCXX_3.4.32", "CXXABI_1.3.15"},
		},
	})

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-22.04",
		MaxVersions: map[string]string{"GLIBC": "2.27", "GLIBCXX": "3.4.30", "CXXABI": "1.3.13"},
	}

	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.20"}, rt, host, elfcheck.Options{})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("error = %v, want ErrRuntimeIncompatible", err)
	}
	var incompat *domain.RuntimeIncompatibleError
	if !errors.As(err, &incompat) {
		t.Fatalf("expected *RuntimeIncompatibleError, got %T", err)
	}
	msg := err.Error()
	for _, want := range []string{"GLIBC_2.34", "2.27", "GLIBCXX_3.4.32", "3.4.30", "CXXABI_1.3.15", "1.3.13"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q should contain %q", msg, want)
		}
	}
}

func TestCheckDir_不足している共有ライブラリとOpenSSL1_1のヒントを出す(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{})

	writeELF(t, filepath.Join(rt, "bin", "mysqld"), elfSpec{
		needed: []string{"libc.so.6", "libssl.so.1.1"},
	})

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-24.04",
		MaxVersions: map[string]string{"GLIBC": "2.39"},
		SearchDirs:  []string{sys},
	}

	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.44"}, rt, host, elfcheck.Options{})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("error = %v, want ErrRuntimeIncompatible", err)
	}
	if !strings.Contains(err.Error(), "libssl.so.1.1") || !strings.Contains(err.Error(), "OpenSSL 1.1") {
		t.Errorf("error %q should name libssl.so.1.1 and OpenSSL 1.1 hint", err.Error())
	}
}

func buildLDCache(t *testing.T, prefixPad int, entries map[string]string) []byte {
	t.Helper()
	le := binary.LittleEndian
	const hdrSize = 48
	const entrySize = 24

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}

	var strtab bytes.Buffer
	type ent struct {
		keyOff uint32
		valOff uint32
	}
	baseOff := uint32(hdrSize + len(keys)*entrySize)
	ents := make([]ent, 0, len(keys))
	for _, k := range keys {
		ko := baseOff + uint32(strtab.Len())
		strtab.WriteString(k)
		strtab.WriteByte(0)
		vo := baseOff + uint32(strtab.Len())
		strtab.WriteString(entries[k])
		strtab.WriteByte(0)
		ents = append(ents, ent{ko, vo})
	}

	var sub bytes.Buffer
	sub.WriteString("glibc-ld.so.cache1.1")
	_ = binary.Write(&sub, le, uint32(len(keys)))
	_ = binary.Write(&sub, le, uint32(strtab.Len()))
	_ = binary.Write(&sub, le, uint8(2))
	sub.Write([]byte{0, 0, 0})
	_ = binary.Write(&sub, le, baseOff+uint32(strtab.Len()))
	sub.Write(make([]byte, 12))
	for _, e := range ents {
		_ = binary.Write(&sub, le, uint32(0x303))
		_ = binary.Write(&sub, le, e.keyOff)
		_ = binary.Write(&sub, le, e.valOff)
		_ = binary.Write(&sub, le, uint32(0))
		_ = binary.Write(&sub, le, uint64(0))
	}
	sub.Write(strtab.Bytes())

	var full bytes.Buffer
	if prefixPad > 0 {
		full.Write(bytes.Repeat([]byte{'X'}, prefixPad))
	}
	full.Write(sub.Bytes())
	return full.Bytes()
}

func TestLoadHostFrom_ld_so_confとcacheとverdefを読む(t *testing.T) {
	tmp := t.TempDir()
	confDir := filepath.Join(tmp, "ld.so.conf.d")
	libDir := filepath.Join(tmp, "usr", "lib", "x86_64-linux-gnu")
	cacheDir := filepath.Join(tmp, "cachelibs")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}

	confPath := filepath.Join(tmp, "ld.so.conf")
	_ = os.WriteFile(confPath, []byte("# comment\ninclude ld.so.conf.d/*.conf\n"+libDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(confDir, "00.conf"), []byte(cacheDir+"\n"), 0o644)

	// Put a wrong-arch libc in search dir and right-arch libc in ld.so.cache to verify arch filtering.
	writeELF(t, filepath.Join(libDir, "libc.so.6"), elfSpec{
		machine: elf.EM_AARCH64,
		verdef:  []string{"libc.so.6", "GLIBC_2.99"},
	})
	cachedLibc := filepath.Join(cacheDir, "libc.so.6")
	writeELF(t, cachedLibc, elfSpec{
		machine: elf.EM_X86_64,
		verdef:  []string{"libc.so.6", "GLIBC_2.2.5", "GLIBC_2.3", "GLIBC_2.3.4", "GLIBC_2.39", "GLIBC_ABI_DT_RELR"},
	})
	writeELF(t, filepath.Join(libDir, "libstdc++.so.6"), elfSpec{
		machine: elf.EM_X86_64,
		verdef:  []string{"libstdc++.so.6", "GLIBCXX_3.4", "GLIBCXX_3.4.33", "CXXABI_1.3", "CXXABI_1.3.15", "CXXABI_FLOAT128"},
	})

	cachePath := filepath.Join(tmp, "ld.so.cache")
	_ = os.WriteFile(cachePath, buildLDCache(t, 16, map[string]string{"libc.so.6": cachedLibc}), 0o644)

	h := elfcheck.LoadHostFrom("amd64", "ubuntu-24.04", elfcheck.HostPaths{
		LDSoConf:  confPath,
		LDSoCache: cachePath,
		ExtraDirs: []string{libDir},
	})
	if h.MaxVersions["GLIBC"] != "2.39" {
		t.Errorf("GLIBC = %q, want 2.39", h.MaxVersions["GLIBC"])
	}
	if h.MaxVersions["GLIBCXX"] != "3.4.33" {
		t.Errorf("GLIBCXX = %q, want 3.4.33", h.MaxVersions["GLIBCXX"])
	}
	if h.MaxVersions["CXXABI"] != "1.3.15" {
		t.Errorf("CXXABI = %q, want 1.3.15", h.MaxVersions["CXXABI"])
	}
	if !h.DefinedVers["GLIBC_ABI_DT_RELR"] || !h.DefinedVers["CXXABI_FLOAT128"] {
		t.Errorf("DefinedVers missing feature tags: %v", h.DefinedVers)
	}
}

func TestLoadHostFrom_壊れたキャッシュや欠損ファイルでもパニックしない(t *testing.T) {
	tmp := t.TempDir()
	conf := filepath.Join(tmp, "ld.so.conf")
	_ = os.WriteFile(conf, []byte("include "+conf+"\n"), 0o644) // recursive self-include bounded by depth
	cache := filepath.Join(tmp, "ld.so.cache")
	_ = os.WriteFile(cache, []byte("glibc-ld.so.cache1.1short"), 0o644)

	h := elfcheck.LoadHostFrom("arm64", "ubuntu-26.04", elfcheck.HostPaths{
		LDSoConf:  conf,
		LDSoCache: cache,
	})
	if len(h.MaxVersions) != 0 {
		t.Errorf("expected empty MaxVersions, got %v", h.MaxVersions)
	}
	for _, arch := range []string{"amd64", "arm64", "riscv64"} {
		p := elfcheck.DefaultHostPaths(arch)
		if len(p.ExtraDirs) == 0 {
			t.Errorf("DefaultHostPaths(%q) returned empty ExtraDirs", arch)
		}
	}
}

func TestCheckDir_PostgreSQLとMySQL5xのラッパーと外部リンクと非ELFを正しく扱う(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{})
	writeELF(t, filepath.Join(sys, "libaio.so.1t64"), elfSpec{})

	// Symlink pointing outside runtime (as FixLibaio creates) must be resolvable via ExtraLibDirs / launcher,
	// without scanning the host file itself.
	if err := os.MkdirAll(filepath.Join(rt, "lib", "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(sys, "libaio.so.1t64"), filepath.Join(rt, "lib", "private", "libaio.so.1")); err != nil {
		t.Fatal(err)
	}

	// MySQL 5.x wrapped launcher + .real binary without RPATH.
	writeELF(t, filepath.Join(rt, "bin", "mysqld.real"), elfSpec{
		typ:    elf.ET_EXEC,
		needed: []string{"libc.so.6", "libaio.so.1"},
	})
	if err := os.WriteFile(filepath.Join(rt, "bin", "mysqld"), []byte("#!/bin/sh\n# db-branch: launcher for a binary without an RPATH\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Non-ELF script, static .a, ET_REL .o, debug dir, *-debug binary, and ELF without versym.
	_ = os.WriteFile(filepath.Join(rt, "bin", "mysqld_safe"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(rt, "bin", "mysqld-debug"), []byte("bad"), 0o755)
	writeELF(t, filepath.Join(rt, "lib", "plugin", "debug", "broken.so"), elfSpec{needed: []string{"libmissing_debug.so.1"}})
	writeELF(t, filepath.Join(rt, "lib", "plugin", "auth_delay.so"), elfSpec{}) // no versym, no needed
	writeELF(t, filepath.Join(rt, "lib", "reloc.o"), elfSpec{typ: elf.ET_REL, needed: []string{"libmissing_rel.so.1"}})

	// RPATH with ${ORIGIN} + PostgreSQL ExtraLibDirs ("lib").
	writeELF(t, filepath.Join(rt, "usr", "lib", "postgresql", "19", "bin", "pg_dump"), elfSpec{
		needed: []string{"libc.so.6", "libpq.so.5"},
	})
	writeELF(t, filepath.Join(rt, "usr", "lib", "x86_64-linux-gnu", "libpq.so.5.19"), elfSpec{
		rpath:  "${ORIGIN}",
		needed: []string{"libc.so.6"},
	})
	if err := os.Symlink("libpq.so.5.19", filepath.Join(rt, "usr", "lib", "x86_64-linux-gnu", "libpq.so.5")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/lib/x86_64-linux-gnu", filepath.Join(rt, "lib_pg")); err != nil {
		t.Fatal(err)
	}

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-24.04",
		MaxVersions: map[string]string{"GLIBC": "2.39"},
		SearchDirs:  []string{sys},
	}
	opts := elfcheck.Options{ExtraLibDirs: []string{"", "lib_pg"}}
	if err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.Postgres, Version: "19.0"}, rt, host, opts); err != nil {
		t.Fatalf("CheckDir unexpected error: %v", err)
	}
	if got := elfcheck.EngineExtraLibDirs(domain.Postgres); len(got) != 1 || got[0] != "lib" {
		t.Errorf("EngineExtraLibDirs(Postgres) = %v", got)
	}
	if got := elfcheck.EngineExtraLibDirs(domain.MySQL); len(got) != 0 {
		t.Errorf("EngineExtraLibDirs(MySQL) = %v", got)
	}
}

func TestCheckDir_アーキテクチャ違い_非数値タグ_よく知られた欠損ライブラリのヒントを返す(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{machine: elf.EM_X86_64})

	// Wrong-arch binary + another valid-arch binary with non-numeric tag and multiple missing libs.
	writeELF(t, filepath.Join(rt, "bin", "wrong"), elfSpec{machine: elf.EM_AARCH64})
	writeELF(t, filepath.Join(rt, "bin", "app"), elfSpec{
		machine: elf.EM_X86_64,
		needed: []string{
			"/abs/missing.so",
			"libssl.so.1.0.0",
			"libaio.so.1",
			"libtinfo.so.5",
			"libncurses.so.6",
			"libnuma.so.1",
			"libxml2.so.2",
			"libicui18n.so.74",
			"libstdc++.so.6",
			"libcustom_unknown.so.1",
		},
		verneed: map[string][]string{
			"libc.so.6":      {"GLIBC_2.2.5", "GLIBC_ABI_DT_RELR"},
			"libstdc++.so.6": {"CXXABI_FLOAT128"},
		},
	})

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-24.04",
		MaxVersions: map[string]string{"GLIBC": "2.39", "CXXABI": "1.3.15"},
		DefinedVers: map[string]bool{"GLIBC_2.39": true}, // missing GLIBC_ABI_DT_RELR & CXXABI_FLOAT128
		SearchDirs:  []string{sys},
	}

	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.11"}, rt, host, elfcheck.Options{Node: "n2"})
	var incompat *domain.RuntimeIncompatibleError
	if !errors.As(err, &incompat) {
		t.Fatalf("expected RuntimeIncompatibleError, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"n2", "EM_AARCH64", "GLIBC_ABI_DT_RELR", "CXXABI_FLOAT128",
		"OpenSSL 1.0", "libaio1t64", "libncurses6", "libnuma1", "libxml2", "ICU", "libstdc++6", "libcustom_unknown.so.1",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestLoadHost_Linux実ホストのlibcを解決できる(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only host verification")
	}
	h := elfcheck.LoadHost(runtime.GOARCH, "")
	if h.MaxVersions["GLIBC"] == "" {
		t.Fatalf("expected non-empty GLIBC max version on Linux host, got %+v", h)
	}
}

func TestCheckDir_絶対パス指定やキャッシュ解決やバージョン比較の境界条件(t *testing.T) {
	// Missing runtimeDir fails cleanly.
	if err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, filepath.Join(t.TempDir(), "missing"), elfcheck.Host{}, elfcheck.Options{}); err == nil {
		t.Fatal("expected error for missing runtimeDir")
	}

	// Symlinked runtimeDir (realRoot != runtimeDir) + absolute ExtraLibDirs + host.CacheLibs + absolute DT_NEEDED.
	realRoot := t.TempDir()
	linkRoot := filepath.Join(t.TempDir(), "rtlink")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}
	absExtra := t.TempDir()
	cacheDir := t.TempDir()
	absLib := filepath.Join(t.TempDir(), "libabs.so")
	writeELF(t, filepath.Join(absExtra, "libextra.so"), elfSpec{})
	writeELF(t, filepath.Join(cacheDir, "libcached.so.1"), elfSpec{})
	writeELF(t, absLib, elfSpec{})

	writeELF(t, filepath.Join(realRoot, "bin", "tool"), elfSpec{
		needed:  []string{"libextra.so", "libcached.so.1", absLib},
		runpath: ": $ORIGIN/../lib :",
		verneed: map[string][]string{
			"libc.so.6": {"GLIBC_2.3", "GLIBC_2.3.4", "GLIBC_2.17", "NON_GLIBC_TAG"},
		},
	})
	// Launcher exists without marker -> not treated as wrapped .real.
	writeELF(t, filepath.Join(realRoot, "bin", "other.real"), elfSpec{})
	_ = os.WriteFile(filepath.Join(realRoot, "bin", "other"), []byte("#!/bin/sh\n"), 0o755)

	host := elfcheck.Host{
		Arch:        "", // exercises wantMachine == 0
		MaxVersions: map[string]string{"GLIBC": "2.3.4"},
		CacheLibs:   map[string][]string{"libcached.so.1": {filepath.Join(cacheDir, "libcached.so.1")}},
	}
	// GLIBC_2.17 > 2.3.4 -> error; then bump host GLIBC to 2.34 -> nil.
	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, linkRoot, host, elfcheck.Options{
		ExtraLibDirs: []string{absExtra, "lib"},
	})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("expected ErrRuntimeIncompatible, got %v", err)
	}
	host.MaxVersions["GLIBC"] = "2.34"
	if err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, linkRoot, host, elfcheck.Options{
		ExtraLibDirs: []string{absExtra, "lib"},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadHostFrom_各種異常系を安全に処理する(t *testing.T) {
	tmp := t.TempDir()
	// Cache without magic.
	noMagic := filepath.Join(tmp, "nomagic.cache")
	_ = os.WriteFile(noMagic, []byte("not-a-cache"), 0o644)
	// Cache with out-of-bounds offsets and missing NUL terminator.
	le := binary.LittleEndian
	var badOffsets bytes.Buffer
	badOffsets.WriteString("glibc-ld.so.cache1.1")
	_ = binary.Write(&badOffsets, le, uint32(1))
	_ = binary.Write(&badOffsets, le, uint32(0))
	_ = binary.Write(&badOffsets, le, uint8(2))
	badOffsets.Write([]byte{0, 0, 0})
	_ = binary.Write(&badOffsets, le, uint32(72))
	badOffsets.Write(make([]byte, 12))
	_ = binary.Write(&badOffsets, le, uint32(0x303))
	_ = binary.Write(&badOffsets, le, uint32(9999)) // out of bounds
	_ = binary.Write(&badOffsets, le, uint32(72))   // points to unterminated tail
	_ = binary.Write(&badOffsets, le, uint32(0))
	_ = binary.Write(&badOffsets, le, uint64(0))
	badOffsets.WriteString("unterminated")
	badCache := filepath.Join(tmp, "badoff.cache")
	_ = os.WriteFile(badCache, badOffsets.Bytes(), 0o644)

	// Invalid verdef file (non-ELF and ELF without versym).
	dir := filepath.Join(tmp, "libs")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "libc.so.6"), []byte("not elf"), 0o644)
	writeELF(t, filepath.Join(dir, "libstdc++.so.6"), elfSpec{}) // no versym

	_ = elfcheck.LoadHostFrom("amd64", "", elfcheck.HostPaths{LDSoCache: noMagic, ExtraDirs: []string{dir}})
	_ = elfcheck.LoadHostFrom("amd64", "", elfcheck.HostPaths{LDSoCache: badCache, ExtraDirs: []string{dir}})
	// LoadHost itself never panics regardless of OS.
	_ = elfcheck.LoadHost("amd64", "ubuntu-24.04")
}

func TestCheckDir_ランチャーサイズ上限と複数バイナリの最大バージョン比較と壊れたシンボリックリンク(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{})
	writeELF(t, filepath.Join(rt, "lib", "private", "libpriv.so.1"), elfSpec{})

	// .real binary without launcher, and .real binary with >4096-byte launcher -> neither gets lib/private implicitly.
	writeELF(t, filepath.Join(rt, "bin", "nolink.real"), elfSpec{needed: []string{"libpriv.so.1"}})
	writeELF(t, filepath.Join(rt, "bin", "big.real"), elfSpec{needed: []string{"libpriv.so.1"}})
	_ = os.WriteFile(filepath.Join(rt, "bin", "big"), bytes.Repeat([]byte{'#'}, 5000), 0o755)

	// Broken symlink inside runtimeDir -> skipped safely.
	_ = os.Symlink("does-not-exist", filepath.Join(rt, "bin", "broken-link"))

	// Two binaries requiring GLIBC_2.31 and GLIBC_2.35 -> max GLIBC_2.35 wins.
	writeELF(t, filepath.Join(rt, "bin", "a"), elfSpec{verneed: map[string][]string{"libc.so.6": {"GLIBC_2.31"}}})
	writeELF(t, filepath.Join(rt, "bin", "b"), elfSpec{verneed: map[string][]string{"libc.so.6": {"GLIBC_2.35"}}})

	host := elfcheck.Host{
		Arch:        "amd64",
		MaxVersions: map[string]string{"GLIBC": "2.x"}, // invalid host version string -> parseVersionNumbers false
		SearchDirs:  []string{sys},
	}
	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, rt, host, elfcheck.Options{})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("expected ErrRuntimeIncompatible, got %v", err)
	}
	if !strings.Contains(err.Error(), "GLIBC_2.35") || !strings.Contains(err.Error(), "libpriv.so.1") {
		t.Errorf("error = %q", err.Error())
	}

	// Empty-segment version in host -> also handled cleanly.
	host.MaxVersions["GLIBC"] = "2..1"
	_ = elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, rt, host, elfcheck.Options{})
}

func TestCheckDir_無効化機能のプラグインを除外する(t *testing.T) {
	rt := t.TempDir()
	sys := t.TempDir()
	writeELF(t, filepath.Join(sys, "libc.so.6"), elfSpec{})
	writeELF(t, filepath.Join(rt, "bin", "postgres"), elfSpec{needed: []string{"libc.so.6"}})
	writeELF(t, filepath.Join(rt, "usr", "lib", "postgresql", "17", "lib", "llvmjit.so"), elfSpec{needed: []string{"libLLVM.so.19.1"}})

	host := elfcheck.Host{Arch: "amd64", SearchDirs: []string{sys}}
	pg := domain.RuntimeRef{Engine: domain.Postgres, Version: "17.12"}
	if err := elfcheck.CheckDir(pg, rt, host, elfcheck.Options{
		SkipNames: elfcheck.EngineSkipNames(domain.Postgres),
	}); err != nil {
		t.Fatalf("expected llvmjit.so to be skipped under jit=off, got %v", err)
	}
	if len(elfcheck.EngineSkipNames(domain.MySQL)) != 0 {
		t.Errorf("expected no default skip names for mysql, got %v", elfcheck.EngineSkipNames(domain.MySQL))
	}

	// Other shared objects must still be checked.
	writeELF(t, filepath.Join(rt, "usr", "lib", "postgresql", "17", "lib", "plpgsql.so"), elfSpec{needed: []string{"libmissing.so.1"}})
	err := elfcheck.CheckDir(pg, rt, host, elfcheck.Options{
		SkipNames: elfcheck.EngineSkipNames(domain.Postgres),
	})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) || !strings.Contains(err.Error(), "libmissing.so.1") {
		t.Fatalf("expected ErrRuntimeIncompatible for libmissing.so.1, got %v", err)
	}

	// MariaDB skips unused optional plugins/tools (galera/rocksdb/oqgraph/connect/cracklib/snappy).
	mdbRT := t.TempDir()
	writeELF(t, filepath.Join(mdbRT, "bin", "mariadbd"), elfSpec{needed: []string{"libc.so.6"}})
	writeELF(t, filepath.Join(mdbRT, "bin", "mariadb-ldb"), elfSpec{needed: []string{"libsnappy.so.1"}})
	if err := os.Symlink("mariadb-ldb", filepath.Join(mdbRT, "bin", "mysql_ldb")); err != nil {
		t.Fatal(err)
	}
	writeELF(t, filepath.Join(mdbRT, "lib", "plugin", "ha_rocksdb.so"), elfSpec{needed: []string{"libsnappy.so.1"}})
	writeELF(t, filepath.Join(mdbRT, "bin", "garbd"), elfSpec{needed: []string{"libssl.so.1.1"}})
	mdb := domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}
	if dirs := elfcheck.EngineExtraLibDirs(domain.MariaDB); len(dirs) != 0 {
		t.Errorf("expected no extra lib dirs for mariadb, got %v", dirs)
	}
	if err := elfcheck.CheckDir(mdb, mdbRT, host, elfcheck.Options{
		ExtraLibDirs: elfcheck.EngineExtraLibDirs(domain.MariaDB),
		SkipNames:    elfcheck.EngineSkipNames(domain.MariaDB),
	}); err != nil {
		t.Fatalf("expected unused MariaDB plugins to be skipped, got %v", err)
	}
}

func TestCheckDir_問題の順序と重複排除と種別境界を固定する(t *testing.T) {
	rt := t.TempDir()
	binDir := filepath.Join(rt, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srvBin := filepath.Join(binDir, "postgres")
	if err := os.WriteFile(srvBin, buildELFWithSyms(t, elf.ET_EXEC, nil, []symDef{{name: "definedSym", defined: true}}), 0o755); err != nil {
		t.Fatal(err)
	}

	// Wrong-arch binary: should record CompatWrongArch and skip verneed/needed checks.
	writeELF(t, filepath.Join(rt, "bin", "01-wrong"), elfSpec{
		machine: elf.EM_AARCH64,
		needed:  []string{"libshould_not_report.so"},
		verneed: map[string][]string{"libc.so.6": {"GLIBC_2.99"}},
	})

	// Symlink to skipped *-debug target should be skipped even though symlink name lacks -debug.
	writeELF(t, filepath.Join(rt, "bin", "helper-debug"), elfSpec{needed: []string{"libdebug_skip.so"}})
	if err := os.Symlink("helper-debug", filepath.Join(rt, "bin", "helper-alias")); err != nil {
		t.Fatal(err)
	}

	// First binary needing libmiss_b.so + GLIBC_2.40 + GLIBCXX_3.4.35 + CXXABI_1.3.16 + non-numeric tags.
	writeELF(t, filepath.Join(rt, "bin", "02-first"), elfSpec{
		needed: []string{"libmiss_b.so"},
		verneed: map[string][]string{
			"libc.so.6":      {"GLIBC_2.40", "GLIBC_ABI_Z", "GLIBC_ABI_A"},
			"libstdc++.so.6": {"GLIBCXX_3.4.35", "CXXABI_1.3.16"},
		},
	})
	// Symlink to 02-first -> deduped via seenFiles[realPath].
	if err := os.Symlink("02-first", filepath.Join(rt, "bin", "02-first-link")); err != nil {
		t.Fatal(err)
	}

	// Second binary needing libmiss_a.so AND libmiss_b.so (libmiss_b already recorded under bin/02-first)
	// plus undefined symbol on ET_DYN -> symbol check skipped because allNeededFound is false!
	if err := os.WriteFile(filepath.Join(rt, "bin", "03-second.so"), buildELFWithSyms(t, elf.ET_DYN, []string{"libmiss_b.so", "libmiss_a.so"}, []symDef{
		{name: "ignored_because_missing_lib", defined: false},
	}), 0o644); err != nil {
		t.Fatal(err)
	}

	// Third ET_EXEC binary with undefined symbol -> ET_EXEC must NOT trigger symCtx check.
	if err := os.WriteFile(filepath.Join(rt, "bin", "04-exec"), buildELFWithSyms(t, elf.ET_EXEC, nil, []symDef{
		{name: "exec_undef_ignored", defined: false},
	}), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fourth ET_DYN binary with all needed libs found (none) and two missing symbols -> sorted by symbol name.
	if err := os.WriteFile(filepath.Join(rt, "bin", "05-ext.so"), buildELFWithSyms(t, elf.ET_DYN, nil, []symDef{
		{name: "sym_z", defined: false},
		{name: "sym_a", defined: false},
	}), 0o644); err != nil {
		t.Fatal(err)
	}

	host := elfcheck.Host{
		Arch:        "amd64",
		Distro:      "ubuntu-24.04",
		MaxVersions: map[string]string{"GLIBC": "2.39"}, // GLIBCXX & CXXABI absent -> !haveHost
		DefinedVers: map[string]bool{"GLIBC_2.39": true},
	}
	err := elfcheck.CheckDir(domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}, rt, host, elfcheck.Options{
		Node:         "n1",
		ServerBinary: srvBin,
	})
	var incompat *domain.RuntimeIncompatibleError
	if !errors.As(err, &incompat) {
		t.Fatalf("expected RuntimeIncompatibleError, got %v", err)
	}

	// Verify exact issue ordering and deduplication:
	// 1) archIssues, 2) maxExceeded (GLIBC, GLIBCXX, CXXABI), 3) sorted nonNum, 4) sorted missingLib, 5) sorted missingSym.
	type wantIssue struct {
		kind     domain.CompatIssueKind
		binary   string
		library  string
		required string
	}
	want := []wantIssue{
		{domain.CompatWrongArch, "bin/01-wrong", "", "EM_AARCH64"},
		{domain.CompatGLIBC, "bin/02-first", "libc.so.6", "2.40"},
		{domain.CompatGLIBCXX, "bin/02-first", "libstdc++.so.6", "3.4.35"},
		{domain.CompatCXXABI, "bin/02-first", "libstdc++.so.6", "1.3.16"},
		{domain.CompatGLIBC, "bin/02-first", "libc.so.6", "GLIBC_ABI_A"},
		{domain.CompatGLIBC, "bin/02-first", "libc.so.6", "GLIBC_ABI_Z"},
		{domain.CompatMissingLib, "bin/03-second.so", "libmiss_a.so", ""},
		{domain.CompatMissingLib, "bin/02-first", "libmiss_b.so", ""},
		{domain.CompatMissingSymbol, "bin/05-ext.so", "postgres", "sym_a"},
		{domain.CompatMissingSymbol, "bin/05-ext.so", "postgres", "sym_z"},
	}
	if len(incompat.Issues) != len(want) {
		t.Fatalf("got %d issues, want %d:\n%+v", len(incompat.Issues), len(want), incompat.Issues)
	}
	for i, w := range want {
		got := incompat.Issues[i]
		if got.Kind != w.kind || got.Binary != w.binary || got.Library != w.library || got.Required != w.required {
			t.Errorf("issue[%d] = %+v, want %+v", i, got, w)
		}
	}
}
