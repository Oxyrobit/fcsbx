package main

// Extra shared directories, like `docker run -v HOST:GUEST[:ro|rw]`, but read-only
// by default: a read-write share is one more guest->host channel (see SECURITY).
// Each volume is served by its own virtiofsd; ro is enforced on the host
// (virtiofsd --readonly), rw volumes get the same .git guard as the workspace.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type Volume struct {
	Host  string `json:"host"`
	Guest string `json:"guest"`
	RW    bool   `json:"rw,omitempty"`
}

const maxVolumes = 8

func (v Volume) mode() string {
	if v.RW {
		return "rw"
	}
	return "ro"
}

func (v Volume) String() string { return v.Host + ":" + v.Guest + ":" + v.mode() }

// guest paths go on the kernel cmdline (space-separated, "," and ":" as our
// separators) and into /etc/fstab: keep them boring.
const badPathChars = " \t\n\"'\\,:#"

// system locations a volume must not shadow (exact path or anything below)
var forbiddenGuest = []string{"/proc", "/sys", "/dev", "/run", "/boot", "/etc", "/usr", "/bin",
	"/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/var/lib", "/home/agent/.claude", "/home/agent/.ssh"}

func under(p, root string) bool { return p == root || strings.HasPrefix(p, root+"/") }

func parseVolume(spec string) (Volume, error) {
	parts := strings.Split(spec, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return Volume{}, fmt.Errorf("volume %q: expected HOST:GUEST[:ro|rw]", spec)
	}
	v := Volume{Host: parts[0], Guest: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
		case "rw":
			v.RW = true
		default:
			return Volume{}, fmt.Errorf("volume %q: mode must be ro or rw", spec)
		}
	}
	if s, ok := strings.CutPrefix(v.Host, "~"); ok && (s == "" || s[0] == '/') {
		v.Host = home() + s
	}
	h, err := filepath.Abs(v.Host)
	if err != nil {
		return Volume{}, err
	}
	if h, err = filepath.EvalSymlinks(h); err != nil {
		return Volume{}, fmt.Errorf("volume %q: %w", spec, err)
	}
	st, err := os.Stat(h)
	if err != nil {
		return Volume{}, err
	}
	if !st.IsDir() {
		return Volume{}, fmt.Errorf("volume %q: %s is not a directory (virtio-fs shares directories only)", spec, h)
	}
	v.Host = h
	if err := checkWorkspace(h); err != nil { // same sensitive-path rules as the workspace
		return Volume{}, fmt.Errorf("volume %q: %w", spec, err)
	}
	if !filepath.IsAbs(v.Guest) || filepath.Clean(v.Guest) != v.Guest || v.Guest == "/" {
		return Volume{}, fmt.Errorf("volume %q: guest path must be absolute and clean", spec)
	}
	if strings.ContainsAny(v.Guest, badPathChars) {
		return Volume{}, fmt.Errorf("volume %q: guest path must not contain spaces, quotes or any of , : # \\", spec)
	}
	if v.Guest == "/home" || v.Guest == "/home/agent" || v.Guest == "/var" {
		return Volume{}, fmt.Errorf("volume %q: would hide %s in the guest", spec, v.Guest)
	}
	for _, f := range forbiddenGuest {
		if under(v.Guest, f) {
			return Volume{}, fmt.Errorf("volume %q: guest path under %s is not allowed", spec, f)
		}
	}
	return v, nil
}

// validateVolumes checks the set: count, no overlap with the workspace mount or between volumes.
func validateVolumes(vols []Volume, ws string) error {
	if len(vols) > maxVolumes {
		return fmt.Errorf("at most %d volumes", maxVolumes)
	}
	for i, v := range vols {
		if under(v.Guest, ws) || under(ws, v.Guest) {
			return fmt.Errorf("volume %s overlaps the workspace mount %s", v, ws)
		}
		for _, w := range vols[i+1:] {
			if under(v.Guest, w.Guest) || under(w.Guest, v.Guest) {
				return fmt.Errorf("volumes %s and %s overlap in the guest", v, w)
			}
		}
	}
	return nil
}

// gitRoots: every host directory the guest can write to (workspace + rw volumes).
func (s *Sandbox) gitRoots() []string {
	var roots []string
	if !s.Clone { // clone mode: the workspace is shared read-only
		roots = append(roots, s.Workspace)
	}
	for _, v := range s.Volumes {
		if v.RW {
			roots = append(roots, v.Host)
		}
	}
	return roots
}

func findGitPathsAll(roots []string) ([]string, error) {
	var all []string
	for _, r := range roots {
		p, err := findGitPaths(r)
		if err != nil {
			return nil, err
		}
		all = append(all, p...)
	}
	slices.Sort(all)
	return slices.Compact(all), nil
}

// volumesArg encodes volumes for fcsbx-init: tag:guestpath:mode,...
func volumesArg(vols []Volume) string {
	var b []string
	for i, v := range vols {
		b = append(b, fmt.Sprintf("vol%d:%s:%s", i, v.Guest, v.mode()))
	}
	return strings.Join(b, ",")
}
