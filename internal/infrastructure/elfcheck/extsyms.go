package elfcheck

import (
	"debug/elf"
	"path/filepath"
	"strings"
)

type extSymChecker struct {
	host        Host
	wantMachine elf.Machine
	serverSyms  map[string]bool
	libCache    map[string]libExports
}

type libExports struct {
	syms   map[string]bool
	needed []string
	dirs   []string
}

func newExtSymChecker(serverBinary string, extraDirs []string, host Host, wantMachine elf.Machine) (*extSymChecker, error) {
	f, err := elf.Open(serverBinary)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &extSymChecker{
		host:        host,
		wantMachine: wantMachine,
		serverSyms:  readDefinedDynSyms(f),
		libCache:    map[string]libExports{},
	}
	if srvNeeded, err := f.ImportedLibraries(); err == nil && len(srvNeeded) > 0 {
		srvDirs := objectSearchDirs(f, serverBinary, serverBinary, filepath.Dir(serverBinary), extraDirs)
		for sym := range c.collectTransitiveSyms(srvNeeded, srvDirs) {
			c.serverSyms[sym] = true
		}
	}
	return c, nil
}

func readDefinedDynSyms(f *elf.File) map[string]bool {
	out := map[string]bool{}
	syms, err := f.DynamicSymbols()
	if err != nil {
		return out
	}
	for _, s := range syms {
		if s.Name != "" && s.Section != elf.SHN_UNDEF {
			out[s.Name] = true
		}
	}
	return out
}

func resolveLibraryPath(lib string, searchDirs []string, host Host, wantMachine elf.Machine) string {
	if strings.Contains(lib, "/") {
		if matchesELFFile(lib, wantMachine) {
			return lib
		}
		return ""
	}
	for _, d := range searchDirs {
		p := filepath.Join(d, lib)
		if matchesELFFile(p, wantMachine) {
			return p
		}
	}
	for _, candidate := range host.CacheLibs[lib] {
		if matchesELFFile(candidate, wantMachine) {
			return candidate
		}
	}
	for _, d := range host.SearchDirs {
		p := filepath.Join(d, lib)
		if matchesELFFile(p, wantMachine) {
			return p
		}
	}
	return ""
}

func (c *extSymChecker) loadLib(path string) libExports {
	if hit, ok := c.libCache[path]; ok {
		return hit
	}
	res := libExports{syms: map[string]bool{}}
	f, err := elf.Open(path)
	if err != nil {
		c.libCache[path] = res
		return res
	}
	defer f.Close()
	res.syms = readDefinedDynSyms(f)
	res.needed, _ = f.ImportedLibraries()
	res.dirs = objectSearchDirs(f, path, path, filepath.Dir(path), nil)
	c.libCache[path] = res
	return res
}

func (c *extSymChecker) missingSymbols(f *elf.File, needed, searchDirs []string) []string {
	syms, err := f.DynamicSymbols()
	if err != nil {
		return nil
	}
	var undef []string
	for _, s := range syms {
		if s.Name == "" || s.Section != elf.SHN_UNDEF {
			continue
		}
		if elf.ST_BIND(s.Info) == elf.STB_WEAK {
			continue
		}
		if !c.serverSyms[s.Name] {
			undef = append(undef, s.Name)
		}
	}
	if len(undef) == 0 {
		return nil
	}

	provided := c.collectTransitiveSyms(needed, searchDirs)

	var missing []string
	for _, name := range undef {
		if !provided[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

func (c *extSymChecker) collectTransitiveSyms(needed, baseDirs []string) map[string]bool {
	type qItem struct {
		lib  string
		dirs []string
	}
	queue := make([]qItem, 0, len(needed))
	for _, lib := range needed {
		queue = append(queue, qItem{lib: lib, dirs: baseDirs})
	}
	visited := map[string]bool{}
	provided := map[string]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		p := resolveLibraryPath(cur.lib, cur.dirs, c.host, c.wantMachine)
		if p == "" || visited[p] {
			continue
		}
		visited[p] = true
		exp := c.loadLib(p)
		for k := range exp.syms {
			provided[k] = true
		}
		subDirs := append(append([]string(nil), exp.dirs...), baseDirs...)
		for _, dep := range exp.needed {
			queue = append(queue, qItem{lib: dep, dirs: subDirs})
		}
	}
	return provided
}
