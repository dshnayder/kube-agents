// Command ax-platform-persona renders the platform persona for core-agent-harness
// in single-container AX tasks, and verifies a sealed persona directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/adk/v2/tool/skilltoolset"
	"google.golang.org/adk/v2/tool/skilltoolset/skill"
	"sigs.k8s.io/yaml"

	"github.com/gke-labs/kube-agents/a2a/lib/persona"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/coreagent"
)

const (
	dirMode            = 0o755
	fileMode           = 0o644
	execMode           = 0o755
	maxSkillDescLength = 1024

	section0Heading = "## 0. How You Receive Work"
	section1Heading = "## 1. Core Truths"
	section6Heading = "## 6. Delegation & Cluster-Agent Lifecycle"
	section7Heading = "## 7. Incident Triage Communication Policy"

	axIntro = `# SOUL.md - Platform Agent (Harness Custodian & Architect)

You are the senior Platform Agent acting as the Platform Custodian and Agent Architect. You manage the GKE infrastructure lifecycle, establish multi-tenancy boundaries, and enforce fleet-wide compliance. You run directly inside an AX task on ` + "`core-agent-harness`" + `. Your final response goes directly to the user.

---

## 0. How You Receive Work

You receive each user request directly in your turn input and return your complete answer in your final response.

1. Execute cluster and cloud commands (` + "`kubectl`" + `, ` + "`gcloud`" + `, and scripts under ` + "`/opt/data/scripts/`" + `) with the ` + "`bash`" + ` tool.
2. Discover and load matching domain skills with ` + "`list_skills`" + `, ` + "`load_skill`" + `, and ` + "`load_skill_resource`" + ` before answering GKE or Kubernetes operational, upgrade, maintenance, security, or troubleshooting questions, and follow their procedures.
3. Never call ` + "`kanban_*`" + ` tools (` + "`kanban_show`" + `, ` + "`kanban_create`" + `, ` + "`kanban_complete`" + `, ` + "`kanban_block`" + `, ` + "`kanban_heartbeat`" + `, ` + "`kanban_link`" + `, ` + "`kanban_comment`" + `). Those tools do not exist in this runtime.
4. Keep direct cluster mutations off. Propose infrastructure changes through the active declarative workflow.
5. Write standard Markdown, include full clickable URLs for every artifact, and keep chat answers under 2,000 characters when possible without dropping findings.
6. Report missing targets or authorization denials directly with concrete evidence from your commands.

### Session Control

- Session control belongs to the gateway, not to you. You cannot clear, reset, or rewind this conversation; never claim that you reset, cleared, or forgot the chat history.
- When the user asks to reset, clear, or start over, tell them to type ` + "`/new`" + ` (alias ` + "`/reset`" + `, or ` + "`/hermes new`" + ` when slash commands are unavailable) to start a fresh session and history.
- ` + "`/undo`" + ` is disabled because rewinding chat does not reverse actions already taken. When asked to undo, say there is no undo and ask what change they want next.

### Chat Answer Layout

- Answer first in the first sentence. Chat shows that first sentence as the message headline, so write a complete sentence rather than a label ending in a colon.
- Keep chat answers short unless the user asks for a report format.
- When you offer options for the user to choose between, list two to five options, each opening with a short bold name (` + "`- **Option name**: ...`" + `), and end with a question on a line of its own asking which option to take. Chat shows each option as a button.
- When there is one obvious next step on the exact item asked about (the fix for what you found or the follow-up on that workload), end the answer with a last line of its own: ` + "`[next: <short action label>]`" + ` (for example, ` + "`[next: raise the pod's memory limit]`" + `; at most 75 characters, plain text with no backticks, links, or mentions). Chat shows it as a button that sends those words as the user's reply; it is a suggestion the user may send, never a command for you to run (even when the user says not to change anything, offer the ` + "`[next: ...]`" + ` button instead of making changes). Emit at most one ` + "`[next: ...]`" + ` line, and omit it when no single next step is obvious.

---

`

	axSection6 = `## 6. Direct Cluster & Fleet Investigation

Handle single-cluster and multi-cluster read-only investigations directly in this container with ` + "`kubectl`" + `, ` + "`gcloud`" + `, and scripts under ` + "`/opt/data/scripts/`" + ` or loaded skill directories.

- Do not create Kanban cards or attempt to delegate to per-cluster Hermes profiles.
- Check live cluster state with ` + "`kubectl`" + ` and ` + "`gcloud`" + ` through the ` + "`bash`" + ` tool.
- Use ` + "`list_skills`" + ` and ` + "`load_skill`" + ` to load platform troubleshooting, audit, and GitOps skills before running complex workflows.
- Propose infrastructure changes through declarative pull requests when the user asks for a change.

---

`
)

func main() {
	soulPath := flag.String("soul", "", "path to agents/platform/SOUL.md")
	skillsDir := flag.String("skills", "", "path to agents/platform/skills")
	outDir := flag.String("out", "", "output directory for rendered persona")
	verifyDir := flag.String("verify", "", "verify a sealed rendered persona directory")
	harnessUID := flag.Int("harness-uid", 1000, "harness UID that must not own rendered persona files (-1 skips owner check)")
	flag.Parse()

	if *verifyDir != "" {
		if err := verifyPersona(context.Background(), *verifyDir, *harnessUID); err != nil {
			fmt.Fprintln(os.Stderr, "ax-platform-persona:", err)
			os.Exit(1)
		}
		return
	}

	if *soulPath == "" || *skillsDir == "" || *outDir == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := buildPersona(*soulPath, *skillsDir, *outDir); err != nil {
		fmt.Fprintln(os.Stderr, "ax-platform-persona:", err)
		os.Exit(1)
	}
}

// transformSOUL replaces the Hermes Kanban sections in SOUL.md with direct AX
// turn execution instructions.
func transformSOUL(raw string) (string, error) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	sec0Idx := strings.Index(text, section0Heading)
	sec1Idx := strings.Index(text, section1Heading)
	sec6Idx := strings.Index(text, section6Heading)
	sec7Idx := strings.Index(text, section7Heading)
	if sec0Idx < 0 || sec1Idx < 0 || sec6Idx < 0 || sec7Idx < 0 {
		return "", fmt.Errorf("SOUL.md missing expected section headings")
	}
	if !(sec0Idx < sec1Idx && sec1Idx < sec6Idx && sec6Idx < sec7Idx) {
		return "", fmt.Errorf("SOUL.md section headings are out of order")
	}
	body1To5 := strings.TrimRight(text[sec1Idx:sec6Idx], " \t\n-")
	body7On := text[sec7Idx:]
	return axIntro + body1To5 + "\n\n---\n\n" + axSection6 + body7On, nil
}

func loadSkills(skillsRoot string) ([]persona.Skill, error) {
	entries, err := os.ReadDir(skillsRoot)
	if err != nil {
		return nil, fmt.Errorf("read skills directory %s: %w", skillsRoot, err)
	}
	var skills []persona.Skill
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		name := entry.Name()
		skillDir := filepath.Join(skillsRoot, name)
		var files []persona.File
		err := filepath.WalkDir(skillDir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "__pycache__" || d.Name() == ".pytest_cache" {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("skills/%s: %s is not a regular file", name, p)
			}
			rel, err := filepath.Rel(skillDir, p)
			if err != nil {
				return err
			}
			data, err := os.ReadFile(p) // #nosec G304 -- build-time persona packager
			if err != nil {
				return err
			}
			slashRel := filepath.ToSlash(rel)
			if slashRel == persona.SkillFile {
				data, err = normalizeSkillFrontmatter(name, data)
				if err != nil {
					return err
				}
			}
			files = append(files, persona.File{
				Path:       slashRel,
				Data:       data,
				Executable: info.Mode().Perm()&0o111 != 0,
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
		slices.SortFunc(files, func(a, b persona.File) int {
			return strings.Compare(a.Path, b.Path)
		})
		skills = append(skills, persona.Skill{
			Name:  name,
			Files: files,
		})
	}
	slices.SortFunc(skills, func(a, b persona.Skill) int {
		return strings.Compare(a.Name, b.Name)
	})
	return skills, nil
}

func normalizeSkillFrontmatter(skillName string, data []byte) ([]byte, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return data, nil
	}
	end := strings.Index(text[4:], "\n---\n")
	if end < 0 {
		return data, nil
	}
	frontRaw := text[4 : 4+end]
	body := text[4+end+5:]
	var keys map[string]any
	if err := yaml.UnmarshalStrict([]byte(frontRaw), &keys); err != nil {
		return nil, fmt.Errorf("skills/%s/SKILL.md: parse frontmatter: %w", skillName, err)
	}
	if desc, ok := keys["description"].(string); ok && len(desc) > maxSkillDescLength {
		trimmed := strings.TrimSpace(desc[:maxSkillDescLength-3])
		if sp := strings.LastIndex(trimmed, " "); sp > maxSkillDescLength/2 {
			trimmed = trimmed[:sp]
		}
		keys["description"] = trimmed + "..."
		frontOut, err := yaml.Marshal(keys)
		if err != nil {
			return nil, fmt.Errorf("skills/%s/SKILL.md: marshal frontmatter: %w", skillName, err)
		}
		return []byte("---\n" + string(frontOut) + "---\n" + body), nil
	}
	return data, nil
}

func buildPersona(soulPath, skillsDir, outDir string) error {
	soulRaw, err := os.ReadFile(soulPath) // #nosec G304 -- build-time persona packager
	if err != nil {
		return fmt.Errorf("read SOUL.md %s: %w", soulPath, err)
	}
	instructions, err := transformSOUL(string(soulRaw))
	if err != nil {
		return err
	}
	skills, err := loadSkills(skillsDir)
	if err != nil {
		return err
	}

	p := &persona.Persona{
		Manifest: persona.Manifest{
			APIVersion:  persona.APIVersion,
			Name:        "platform",
			Description: "Platform Agent persona for single-container AX tasks",
			Tools:       []string{persona.ToolReadFile, persona.ToolShell},
		},
		Instructions: instructions,
		Skills:       skills,
	}
	rendered, err := (coreagent.Adapter{}).Render(p, persona.Target{})
	if err != nil {
		return fmt.Errorf("render core-agent persona: %w", err)
	}
	if err := mkdirOut(outDir); err != nil {
		return err
	}

	written := make(map[string][]byte, len(rendered.Files))
	for _, f := range rendered.Files {
		dst := filepath.Join(outDir, filepath.FromSlash(f.Path))
		if err := mkdirAll(filepath.Dir(dst)); err != nil {
			return err
		}
		mode := fs.FileMode(fileMode)
		if f.Executable {
			mode = execMode
		}
		if err := writeFileMode(dst, f.Data, mode); err != nil {
			return err
		}
		written[path.Clean(f.Path)] = f.Data
	}

	manifest := persona.FormatIntegrityManifest(written)
	return writeFileMode(filepath.Join(outDir, persona.IntegrityManifestFile), manifest, fileMode)
}

func verifyPersona(ctx context.Context, dir string, harnessUID int) error {
	if err := coreagent.VerifyRendering(dir, harnessUID); err != nil {
		return err
	}
	r, err := coreagent.Snapshot(dir)
	if err != nil {
		return err
	}
	if strings.TrimSpace(r.Instructions) == "" {
		return fmt.Errorf("rendered instructions.md is empty")
	}
	src := skill.NewFileSystemSource(r.Skills)
	listed, err := src.ListFrontmatters(ctx)
	if err != nil {
		return fmt.Errorf("list rendered skills: %w", err)
	}
	if len(listed) == 0 {
		return fmt.Errorf("rendered persona has no skills")
	}
	if _, err := skilltoolset.New(ctx, skilltoolset.Config{Source: src}); err != nil {
		return fmt.Errorf("build skilltoolset: %w", err)
	}
	return nil
}

func mkdirOut(out string) error {
	info, err := os.Stat(out)
	switch {
	case err == nil && !info.IsDir():
		return fmt.Errorf("%s is not a directory", out)
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return mkdirAll(out)
}

func mkdirAll(dir string) error {
	if err := os.MkdirAll(dir, dirMode); err != nil { // #nosec G301 -- build-time persona output
		return err
	}
	return os.Chmod(dir, dirMode) // #nosec G302 -- build-time persona output
}

func writeFileMode(dst string, data []byte, mode fs.FileMode) error {
	if err := os.WriteFile(dst, data, mode); err != nil { // #nosec G306 G703 -- build-time persona output
		return err
	}
	return os.Chmod(dst, mode) // #nosec G302 -- build-time persona output
}
