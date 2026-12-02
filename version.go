package agentkit

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// rootContentVersion hashes the root's build inputs (config.json,
// mcp.json, agents/, skills/, subagents/) so assemblies are rebuilt
// exactly when an install changes something (Bab 3: "install =
// writing a file"). Credential values are hashed, never stored.
func rootContentVersion(root string) string {
	h := sha256.New()
	var files []string
	for _, top := range []string{"config.json", "mcp.json", "agents", "skills", "subagents"} {
		p := filepath.Join(root, top)
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		_ = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				files = append(files, path)
			}
			return nil
		})
	}
	sort.Strings(files)
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{0})
		if b, err := os.ReadFile(f); err == nil {
			h.Write(b)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ScopeHash is the session-key scope component: sha256 of the
// host-provided scope ID (Bab 5).
func ScopeHash(scopeID string) string {
	sum := sha256.Sum256([]byte(scopeID))
	return hex.EncodeToString(sum[:])
}
