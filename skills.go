package agentkit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Skill is one entry of the global skills directory (Bab 6.2): a
// folder under Root/skills holding a SKILL.md whose frontmatter
// carries name + description and whose body is the skill's full
// instructions. The body is disclosed progressively — only the
// catalog line enters system prompts.
type Skill struct {
	Name        string
	Description string
	Body        string
	Dir         string
}

// LoadSkills reads the global skills directory. Invalid or unsafe
// entries are skipped and logged (Bab 3, Bab 6.2 audit scan).
func LoadSkills(root string, logger *slog.Logger) ([]Skill, error) {
	skillsDir := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skillsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("agentkit: read skills dir: %w", err)
	}
	var out []Skill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		dir := filepath.Join(skillsDir, name)
		data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if err != nil {
			logger.Warn("agentkit: skill skipped, SKILL.md unreadable", "skill", name, "err", err)
			continue
		}
		sk, err := ParseSkill(name, string(data))
		if err != nil {
			logger.Warn("agentkit: skill skipped", "skill", name, "err", err)
			continue
		}
		sk.Dir = dir
		out = append(out, sk)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ParseSkill parses one SKILL.md document.
func ParseSkill(dirName, doc string) (Skill, error) {
	fields, body, err := parseFrontmatter(doc)
	if err != nil {
		return Skill{}, err
	}
	name := fields["name"]
	if name == "" {
		name = dirName
	}
	if err := ScanSkillText(doc); err != nil {
		return Skill{}, err
	}
	return Skill{Name: name, Description: fields["description"], Body: body}, nil
}

// ScanSkillText is the skills audit scanner (Bab 6.2): it rejects
// text carrying hidden Unicode (zero-width and tag characters) or
// bidirectional control characters — the classic vectors for
// smuggling invisible instructions into a skill.
func ScanSkillText(doc string) error {
	for _, r := range doc {
		switch {
		case r >= 0x202A && r <= 0x202E, // bidi embeddings/overrides
			r >= 0x2066 && r <= 0x2069,   // bidi isolates
			r >= 0x200B && r <= 0x200F,   // zero-width + LRM/RLM
			r == 0xFEFF,                  // BOM / zero-width no-break space
			r >= 0xE0020 && r <= 0xE007F: // tag characters
			return fmt.Errorf("skill audit: hidden/bidi unicode U+%04X present", r)
		}
	}
	return nil
}

// SkillCatalog renders the one-line-per-skill catalog that enters
// system prompts (Bab 6.2). Bodies are never included.
func SkillCatalog(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills (global directory). To use one, call the use_skill tool with its name, or ask the user to invoke it with /<name>:\n")
	for _, sk := range skills {
		fmt.Fprintf(&b, "- %s — %s\n", sk.Name, sk.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FindSkill returns the named skill from a loaded directory.
func FindSkill(skills []Skill, name string) (Skill, bool) {
	for _, sk := range skills {
		if sk.Name == name {
			return sk, true
		}
	}
	return Skill{}, false
}
