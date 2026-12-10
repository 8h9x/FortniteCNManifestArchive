package manifest

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
)

type Manifest struct {
	Packages []Package
}

type Package struct {
	Filename  string
	URL       string
	Hash      string // lowercase hex MD5
	SizeBytes int64
}

// ArchiveGroup is one 7z archive, possibly split into numbered volumes (.7z.001, .7z.002, ...).
type ArchiveGroup struct {
	Name  string
	Parts []Package
}

// Decode reads a *_version.list manifest. Only the [PackageInfo] entries are used.
func Decode(r io.Reader) (Manifest, error) {
	var m Manifest
	var section string

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			section = line[1 : len(line)-1]
			continue
		}
		if section != "PackageInfo" {
			continue
		}

		_, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		fields := strings.Split(strings.TrimSpace(value), "?")
		if len(fields) < 4 {
			return Manifest{}, fmt.Errorf("invalid package entry %q: want filename?url?md5?size", value)
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return Manifest{}, fmt.Errorf("invalid size for %q: %w", fields[0], err)
		}
		m.Packages = append(m.Packages, Package{
			Filename:  fields[0],
			URL:       fields[1],
			Hash:      fields[2],
			SizeBytes: size,
		})
	}
	if err := scanner.Err(); err != nil {
		return Manifest{}, err
	}
	if len(m.Packages) == 0 {
		return Manifest{}, errors.New("manifest contains no packages")
	}
	return m, nil
}

// DepotName derives the WeGame depot name (e.g. "RailGame_2000196_1-0.0.0.49") from the first package,
// which is always the installer .exe. Decode guarantees at least one package.
func (m Manifest) DepotName() string {
	name := m.Packages[0].Filename
	if base, ok := strings.CutSuffix(name, ".exe"); ok {
		return base
	}
	for _, marker := range []string{"__", "_.7z", ".7z"} {
		if i := strings.Index(name, marker); i > 0 {
			return name[:i]
		}
	}
	return name
}

// ArchiveGroups groups the 7z packages by archive name, with each group's parts in volume order.
// Anything that isn't a 7z archive (such as the installer .exe) is skipped.
func (m Manifest) ArchiveGroups() []ArchiveGroup {
	type volume struct {
		index int
		pkg   Package
	}
	var names []string
	volumes := map[string][]volume{}

	for _, pkg := range m.Packages {
		name, index, ok := splitVolume(pkg.Filename)
		if !ok {
			continue
		}
		if _, seen := volumes[name]; !seen {
			names = append(names, name)
		}
		volumes[name] = append(volumes[name], volume{index, pkg})
	}

	groups := make([]ArchiveGroup, 0, len(names))
	for _, name := range names {
		vols := volumes[name]
		slices.SortFunc(vols, func(a, b volume) int { return cmp.Compare(a.index, b.index) })

		group := ArchiveGroup{Name: name, Parts: make([]Package, len(vols))}
		for i, v := range vols {
			group.Parts[i] = v.pkg
		}
		groups = append(groups, group)
	}
	return groups
}

// splitVolume splits "x.7z" or "x.7z.003" into the archive name and volume number.
func splitVolume(filename string) (name string, index int, ok bool) {
	if strings.HasSuffix(filename, ".7z") {
		return filename, 1, true
	}
	ext := path.Ext(filename)
	name = strings.TrimSuffix(filename, ext)
	if !strings.HasSuffix(name, ".7z") {
		return "", 0, false
	}
	index, err := strconv.Atoi(strings.TrimPrefix(ext, "."))
	if err != nil {
		return "", 0, false
	}
	return name, index, true
}

// RewriteHost swaps the host of rawURL for host. An empty host leaves rawURL unchanged.
func RewriteHost(rawURL, host string) (string, error) {
	if host == "" {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Host = host
	return u.String(), nil
}

// VersionListName returns the *_version.list filename referenced by a WeGame *_verify.json file.
func VersionListName(verifyJSON []byte) (string, error) {
	var wrapper struct {
		JSONEncodeFiles string `json:"json_encode_files"`
	}
	if err := json.Unmarshal(verifyJSON, &wrapper); err != nil {
		return "", err
	}
	if wrapper.JSONEncodeFiles == "" {
		return "", errors.New("missing json_encode_files")
	}

	var files []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(wrapper.JSONEncodeFiles), &files); err != nil {
		return "", err
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name, "_version.list") {
			return path.Base(f.Name), nil
		}
	}
	return "", errors.New("no *_version.list entry found")
}
