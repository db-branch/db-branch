package elfcheck

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Host describes the host's dynamic linker search paths, ld.so.cache, and
// libc/libstdc++ symbol versions.
type Host struct {
	Arch        string
	Distro      string
	MaxVersions map[string]string
	DefinedVers map[string]bool
	CacheLibs   map[string][]string
	SearchDirs  []string
}

// HostPaths overrides the host filesystem locations read by LoadHostFrom.
type HostPaths struct {
	LDSoConf  string
	LDSoCache string
	ExtraDirs []string
}

// DefaultHostPaths returns the standard Linux ld.so locations for arch.
func DefaultHostPaths(arch string) HostPaths {
	multiarch := map[string]string{
		"amd64": "x86_64-linux-gnu",
		"arm64": "aarch64-linux-gnu",
	}[arch]
	var dirs []string
	if multiarch != "" {
		dirs = append(dirs, "/lib/"+multiarch, "/usr/lib/"+multiarch)
	}
	dirs = append(dirs, "/lib64", "/usr/lib64", "/lib", "/usr/lib")
	return HostPaths{
		LDSoConf:  "/etc/ld.so.conf",
		LDSoCache: "/etc/ld.so.cache",
		ExtraDirs: dirs,
	}
}

// LoadHost inspects the current Linux host's dynamic linker configuration and
// libc.so.6 / libstdc++.so.6 symbol definitions.
func LoadHost(arch, distro string) Host {
	return LoadHostFrom(arch, distro, DefaultHostPaths(arch))
}

// LoadHostFrom inspects host files at paths. Missing files are tolerated so
// minimal environments or tests still yield a valid Host.
func LoadHostFrom(arch, distro string, paths HostPaths) Host {
	h := Host{
		Arch:        arch,
		Distro:      distro,
		MaxVersions: map[string]string{},
		DefinedVers: map[string]bool{},
		CacheLibs:   map[string][]string{},
	}
	if paths.LDSoConf != "" {
		h.SearchDirs = appendUnique(h.SearchDirs, parseLDSoConf(paths.LDSoConf, 4)...)
	}
	h.SearchDirs = appendUnique(h.SearchDirs, paths.ExtraDirs...)
	if paths.LDSoCache != "" {
		h.CacheLibs = parseLDSoCache(paths.LDSoCache)
	}

	wantMachine := hostMachine(arch)
	maxParts := map[string][]int{}
	for _, soname := range []string{"libc.so.6", "libstdc++.so.6"} {
		libPath := findHostLibrary(soname, h.CacheLibs, h.SearchDirs, wantMachine)
		if libPath == "" {
			continue
		}
		readSymbolVersions(libPath, h.DefinedVers, h.MaxVersions, maxParts)
	}
	return h
}

func findHostLibrary(soname string, cache map[string][]string, dirs []string, wantMachine elf.Machine) string {
	for _, p := range cache[soname] {
		if matchesELFFile(p, wantMachine) {
			return p
		}
	}
	for _, d := range dirs {
		p := filepath.Join(d, soname)
		if matchesELFFile(p, wantMachine) {
			return p
		}
	}
	return ""
}

func readSymbolVersions(path string, defined map[string]bool, maxVers map[string]string, maxParts map[string][]int) {
	f, err := elf.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if f.SectionByType(elf.SHT_DYNSYM) == nil || f.SectionByType(elf.SHT_GNU_VERSYM) == nil {
		return
	}
	vers, err := f.DynamicVersions()
	if err != nil {
		return
	}
	for _, v := range vers {
		if v.Name == "" {
			continue
		}
		fam, ver, parts, isNum := parseSymbolVersion(v.Name)
		if fam == "" {
			continue
		}
		defined[v.Name] = true
		if isNum {
			if cur, ok := maxParts[fam]; !ok || compareVersionParts(parts, cur) > 0 {
				maxParts[fam] = parts
				maxVers[fam] = ver
			}
		}
	}
}

func parseLDSoConf(path string, depth int) []string {
	if depth <= 0 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var dirs []string
	baseDir := filepath.Dir(path)
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "include"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			for _, pat := range strings.Fields(rest) {
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(baseDir, pat)
				}
				matches, err := filepath.Glob(pat)
				if err != nil {
					continue
				}
				sort.Strings(matches)
				for _, m := range matches {
					dirs = appendUnique(dirs, parseLDSoConf(m, depth-1)...)
				}
			}
			continue
		}
		dirs = appendUnique(dirs, filepath.Clean(line))
	}
	return dirs
}

const ldCacheMagicNew = "glibc-ld.so.cache1.1"

func parseLDSoCache(path string) map[string][]string {
	out := map[string][]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	base := bytes.Index(data, []byte(ldCacheMagicNew))
	if base < 0 {
		return out
	}
	sub := data[base:]
	// struct cache_file_new: 20s magic, uint32 nlibs, uint32 len_strings,
	// uint8 flags, 3B pad, uint32 extension_offset, 3*uint32 unused = 48 bytes.
	const hdrSize = 48
	const entrySize = 24
	if len(sub) < hdrSize {
		return out
	}
	le := binary.LittleEndian
	nlibs := int(le.Uint32(sub[20:24]))
	if nlibs <= 0 || hdrSize+nlibs*entrySize > len(sub) {
		return out
	}
	for i := 0; i < nlibs; i++ {
		off := hdrSize + i*entrySize
		// struct file_entry_new: int32 flags, uint32 key, uint32 value, uint32 osversion, uint64 hwcap.
		keyOff := int(le.Uint32(sub[off+4 : off+8]))
		valOff := int(le.Uint32(sub[off+8 : off+12]))
		key, ok1 := readCStr(sub, keyOff)
		val, ok2 := readCStr(sub, valOff)
		if ok1 && ok2 && key != "" && val != "" {
			out[key] = append(out[key], val)
		}
	}
	return out
}

func readCStr(buf []byte, off int) (string, bool) {
	if off < 0 || off >= len(buf) {
		return "", false
	}
	end := bytes.IndexByte(buf[off:], 0)
	if end < 0 {
		return "", false
	}
	return string(buf[off : off+end]), true
}
