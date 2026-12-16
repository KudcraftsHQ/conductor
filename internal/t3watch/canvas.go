package t3watch

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type canvasTargetsFile struct {
	Targets []canvasTarget `json:"targets"`
}

type canvasTarget struct {
	ID        string           `json:"id"`
	Port      int              `json:"port"`
	Conductor *canvasConductor `json:"conductor"`
}

type canvasConductor struct {
	Project  string `json:"project"`
	Worktree string `json:"worktree"`
}

type canvasTargets struct {
	keys  map[string]struct{}
	ports map[int]struct{}
}

// loadCanvasTargets reads registered kudcanvas targets from
// ~/.config/kud-canvas/targets.json. Missing or malformed files yield an empty
// set so conductor works identically when kudcanvas is not installed.
func loadCanvasTargets() canvasTargets {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return canvasTargets{}
	}
	return loadCanvasTargetsFrom(filepath.Join(home, ".config", "kud-canvas", "targets.json"))
}

func loadCanvasTargetsFrom(path string) canvasTargets {
	raw, err := os.ReadFile(path)
	if err != nil {
		return canvasTargets{}
	}
	var parsed canvasTargetsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return canvasTargets{}
	}
	out := canvasTargets{
		keys:  make(map[string]struct{}, len(parsed.Targets)),
		ports: make(map[int]struct{}, len(parsed.Targets)),
	}
	for _, t := range parsed.Targets {
		if t.Conductor != nil && t.Conductor.Project != "" && t.Conductor.Worktree != "" {
			out.keys[t.Conductor.Project+"/"+t.Conductor.Worktree] = struct{}{}
		}
		if t.Port > 0 {
			out.ports[t.Port] = struct{}{}
		}
	}
	return out
}

func (c canvasTargets) matches(project, worktree string, ports []int) bool {
	if len(c.keys) == 0 && len(c.ports) == 0 {
		return false
	}
	if _, ok := c.keys[project+"/"+worktree]; ok {
		return true
	}
	for _, p := range ports {
		if _, ok := c.ports[p]; ok {
			return true
		}
	}
	return false
}
