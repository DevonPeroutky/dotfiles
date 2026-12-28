package operations

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	omp       = "/opt/homebrew/bin/omp"
	skillsDir = ".omp/agent/skills"
)

type ompPackages struct {
	Marketplace struct {
		Name, Source string
		Plugins      []string
	}
	TextToCad struct {
		Version, Revision string
		Skills            []string
	}
}

type ompPlan struct {
	packages         ompPackages
	marketplace, cad bool
	plugins, skills  []string
}

func (p ompPlan) missing() []string {
	var items []string
	if p.marketplace {
		items = append(items, "marketplace "+p.packages.Marketplace.Name)
	}
	for _, id := range p.plugins {
		items = append(items, "user plugin "+id)
	}
	if p.cad {
		items = append(items, "cad command")
	}
	for _, name := range p.skills {
		items = append(items, "skill "+name)
	}
	return items
}

func defaultOMPProfile(home string) error {
	profile, ok := os.LookupEnv("OMP_PROFILE")
	if !ok {
		profile = os.Getenv("PI_PROFILE")
	}
	if name := strings.TrimSpace(profile); name != "" && name != "default" {
		return fmt.Errorf("select the default OMP profile (unset OMP_PROFILE and PI_PROFILE)")
	}
	for _, key := range []string{"PI_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		if os.Getenv(key) != "" {
			return fmt.Errorf("unset %s to use the default OMP directory %s", key, filepath.Join(home, ".omp/agent"))
		}
	}
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		root := filepath.Join(data, "omp")
		if _, err := os.Stat(root); err == nil {
			return fmt.Errorf("OMP uses %s; only the default non-XDG plugin directory is supported", root)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Never include registry content (which can contain credentials) in diagnostics.
func readOMPJSON(path string, dest any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file at %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, dest) != nil {
		return fmt.Errorf("invalid JSON or unsupported format in %s", path)
	}
	return nil
}

func (d *ompPackages) load(repo string) error {
	path := filepath.Join(repo, "packages/omp.json")
	if err := readOMPJSON(path, d); err != nil {
		return err
	}
	m, cad := d.Marketplace, d.TextToCad
	name := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
	if !name.MatchString(m.Name) || !regexp.MustCompile(`^git@github\.com:[\w.-]+/[\w.-]+\.git$`).MatchString(m.Source) {
		return fmt.Errorf("invalid marketplace name or GitHub SSH source in %s", path)
	}
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(cad.Version) || !regexp.MustCompile(`^[0-9a-fA-F]{40}$`).MatchString(cad.Revision) {
		return fmt.Errorf("invalid textToCad version or revision in %s", path)
	}
	for kind, names := range map[string][]string{"plugins": m.Plugins, "skills": cad.Skills} {
		if len(names) == 0 {
			return fmt.Errorf("missing %s in %s", kind, path)
		}
		seen := make(map[string]bool)
		for _, n := range names {
			key := strings.ToLower(n)
			if !name.MatchString(n) || seen[key] {
				return fmt.Errorf("invalid or duplicate name in %s in %s", kind, path)
			}
			seen[key] = true
		}
	}
	return nil
}

func (p *ompPlan) inspectMarketplace(home string) error {
	m := p.packages.Marketplace
	path := filepath.Join(home, ".omp/marketplaces.json")
	var registry struct {
		Version      int
		Marketplaces []struct{ Name, SourceURI, CatalogPath string }
	}
	p.marketplace = true
	if err := readOMPJSON(path, &registry); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if registry.Version != 1 || registry.Marketplaces == nil {
		return fmt.Errorf("unsupported marketplace registry: %s", path)
	}
	for _, entry := range registry.Marketplaces {
		if entry.Name == "" || entry.SourceURI == "" || !filepath.IsAbs(entry.CatalogPath) {
			return fmt.Errorf("incomplete marketplace entry in %s", path)
		}
		if entry.Name != m.Name && entry.SourceURI != m.Source {
			continue
		}
		if !p.marketplace || entry.Name != m.Name || entry.SourceURI != m.Source {
			return fmt.Errorf("marketplace name or source conflict for %s in %s", m.Name, path)
		}
		var catalog struct {
			Name    string
			Plugins []struct{ Name string }
		}
		if err := readOMPJSON(entry.CatalogPath, &catalog); err != nil {
			return err
		}
		if catalog.Name != m.Name || catalog.Plugins == nil {
			return fmt.Errorf("expected marketplace %s at %s", m.Name, entry.CatalogPath)
		}
		available := make(map[string]bool)
		for _, plugin := range catalog.Plugins {
			available[plugin.Name] = true
		}
		for _, name := range m.Plugins {
			if !available[name] {
				return fmt.Errorf("plugin %s missing from %s", name, entry.CatalogPath)
			}
		}
		p.marketplace = false
	}
	return nil
}

func (p *ompPlan) inspectPlugins(home string) error {
	if err := p.inspectMarketplace(home); err != nil {
		return err
	}
	path := filepath.Join(home, ".omp/plugins/installed_plugins.json")
	var installed struct {
		Version int
		Plugins map[string][]struct{ Scope, InstallPath string }
	}
	if err := readOMPJSON(path, &installed); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else if installed.Version != 2 || installed.Plugins == nil {
		return fmt.Errorf("unsupported plugin registry: %s", path)
	}
	m := p.packages.Marketplace
	for _, name := range m.Plugins {
		id := name + "@" + m.Name
		found := false
		entries, exists := installed.Plugins[id]
		if exists && entries == nil {
			return fmt.Errorf("invalid entries for %s in %s", id, path)
		}
		for _, entry := range entries {
			if entry.Scope == "" || !filepath.IsAbs(entry.InstallPath) {
				return fmt.Errorf("invalid entry for %s in %s", id, path)
			}
			if entry.Scope != "user" {
				continue
			}
			info, err := os.Stat(entry.InstallPath)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("broken user installation of %s at %s", id, entry.InstallPath)
			}
			found = true
		}
		if !found {
			p.plugins = append(p.plugins, id)
		}
	}
	return nil
}

func checkSkill(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a real skill directory: %s", dir)
	}
	path := filepath.Join(dir, "SKILL.md")
	info, err = os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular file: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	s := bufio.NewScanner(file)
	if s.Scan() && s.Text() == "---" {
		matched := false
		for s.Scan() {
			if s.Text() == "---" {
				if matched {
					return nil
				}
				break
			}
			if strings.TrimSpace(s.Text()) == "repository: earthtojake/text-to-cad" {
				matched = true
			}
		}
	}
	if err := s.Err(); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return fmt.Errorf("expected earthtojake/text-to-cad frontmatter in %s", path)
}

func inspectOMP(repo, home string) (ompPlan, error) {
	var p ompPlan
	if err := defaultOMPProfile(home); err != nil {
		return p, err
	}
	if err := p.packages.load(repo); err != nil {
		return p, err
	}
	for _, relative := range []string{skillsDir + "/cad", ".omp/plugins/installed_plugins.json", ".local/bin/cad"} {
		if err := safeParent(home, relative); err != nil {
			return p, err
		}
	}
	if err := p.inspectPlugins(home); err != nil {
		return p, fmt.Errorf("check registrations with omp plugin marketplace list and omp plugin list: %w", err)
	}
	cad := filepath.Join(home, ".local/bin/cad")
	if _, err := exec.LookPath(cad); err != nil {
		if _, err := os.Lstat(cad); !os.IsNotExist(err) {
			return p, fmt.Errorf("resolve conflicting cad executable at %s", cad)
		}
		_, err := exec.LookPath("cad")
		p.cad = err != nil
	}
	for _, name := range p.packages.TextToCad.Skills {
		dir := filepath.Join(home, skillsDir, name)
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			p.skills = append(p.skills, name)
		} else if err := checkSkill(dir); err != nil {
			return p, fmt.Errorf("resolve conflicting OMP skill before setup: %w", err)
		}
	}
	return p, nil
}

func installOMP(ctx context.Context, repo, home string, stdout, stderr io.Writer) error {
	p, err := inspectOMP(repo, home)
	if err != nil || len(p.missing()) == 0 {
		return err
	}
	bin := filepath.Join(home, ".local/bin")
	env := append(os.Environ(), "HOME="+home, "PATH=/opt/homebrew/bin:/opt/homebrew/sbin:"+bin+":"+os.Getenv("PATH"), "UV_TOOL_BIN_DIR="+bin)
	if p.marketplace {
		if err := run(ctx, stdout, stderr, "/private/tmp", env, omp, "plugin", "marketplace", "add", p.packages.Marketplace.Source); err != nil {
			return err
		}
		// OMP can treat name@marketplace as npm if registration failed.
		if err := p.inspectMarketplace(home); err != nil {
			return fmt.Errorf("check omp plugin marketplace list: %w", err)
		}
		if p.marketplace {
			return fmt.Errorf("OMP did not register %s; check omp plugin marketplace list", p.packages.Marketplace.Name)
		}
	}
	for _, id := range p.plugins {
		if err := run(ctx, stdout, stderr, "/private/tmp", env, omp, "plugin", "install", "--scope", "user", id); err != nil {
			return err
		}
	}
	if p.cad {
		if err := run(ctx, stdout, stderr, "/private/tmp", env, "/opt/homebrew/bin/uv", "tool", "install", "cad=="+p.packages.TextToCad.Version); err != nil {
			return err
		}
	}
	if len(p.skills) != 0 {
		if err := p.installSkills(ctx, home, env, stdout, stderr); err != nil {
			return err
		}
	}
	remaining, err := inspectOMP(repo, home)
	if err != nil {
		return err
	}
	if items := remaining.missing(); len(items) != 0 {
		return fmt.Errorf("still missing after OMP setup: %s", strings.Join(items, ", "))
	}
	return nil
}

func (p ompPlan) installSkills(ctx context.Context, home string, env []string, stdout, stderr io.Writer) error {
	root := filepath.Join(home, skillsDir)
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(root), ".text-to-cad-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for _, args := range [][]string{
		{"init", "-q"},
		{"fetch", "--depth=1", "https://github.com/earthtojake/text-to-cad.git", p.packages.TextToCad.Revision},
		{"checkout", "--quiet", "--detach", "FETCH_HEAD"},
	} {
		if err := run(ctx, stdout, stderr, tmp, env, "/opt/homebrew/bin/git", args...); err != nil {
			return err
		}
	}
	for _, name := range p.skills {
		if err := checkSkill(filepath.Join(tmp, "skills", name)); err != nil {
			return err
		}
	}
	for _, name := range p.skills {
		dest := filepath.Join(root, name)
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			return fmt.Errorf("skill destination unavailable: %s", dest)
		}
		if err := os.Rename(filepath.Join(tmp, "skills", name), dest); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "Installed OMP skill", name)
	}
	return nil
}
