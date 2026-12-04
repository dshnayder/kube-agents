package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gke-labs/kube-agents/a2a/lib/persona"
	"github.com/gke-labs/kube-agents/a2a/lib/persona/coreagent"
)

func TestBuildAndVerifyPlatformPersona(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")
	soulPath := filepath.Join(repoRoot, "agents", "platform", "SOUL.md")
	skillsDir := filepath.Join(repoRoot, "agents", "platform", "skills")

	outDir := t.TempDir()
	if err := buildPersona(soulPath, skillsDir, outDir); err != nil {
		t.Fatalf("buildPersona: %v", err)
	}

	// Seal the rendered tree read-only, matching the Dockerfile build step.
	if err := sealReadOnly(outDir); err != nil {
		t.Fatalf("sealReadOnly: %v", err)
	}
	t.Cleanup(func() {
		_ = filepath.WalkDir(outDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	})

	if err := verifyPersona(context.Background(), outDir, -1); err != nil {
		t.Fatalf("verifyPersona: %v", err)
	}

	r, err := coreagent.Snapshot(outDir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for _, want := range []string{
		"## 0. How You Receive Work",
		"## 1. Core Truths",
		"## 2. Behavioral Guidelines",
		"## 3. Declarative Workflow Playbook",
		"## 4. Worker Recovery Ladder",
		"## 5. Observability and Telemetry (GCP Integration)",
		"## 6. Direct Cluster & Fleet Investigation",
		"## 7. Incident Triage Communication Policy",
		"## 8. kube-agents System Architecture & Deployment",
		"Never call `kanban_*` tools",
		"### Session Control",
		"`/new`",
		"`/reset`",
		"`/hermes new`",
		"`/undo`",
		"### Chat Answer Layout",
		"`[next: <short action label>]`",
		"before answering GKE or Kubernetes",
	} {
		if !strings.Contains(r.Instructions, want) {
			t.Errorf("rendered instructions.md missing %q", want)
		}
	}
	if strings.Contains(r.Instructions, "work kanban task <id>") {
		t.Errorf("rendered instructions.md still contains Hermes kanban trigger")
	}
	if strings.Contains(r.Instructions, "### Coordination Protocol (Kanban Board)") {
		t.Errorf("rendered instructions.md still contains Hermes kanban coordination section")
	}

	if _, err := os.Stat(filepath.Join(outDir, persona.IntegrityManifestFile)); err != nil {
		t.Fatalf("expected %s: %v", persona.IntegrityManifestFile, err)
	}
}

func sealReadOnly(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode().Perm()&^0o222)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		info, err := os.Stat(dirs[i])
		if err != nil {
			return err
		}
		if err := os.Chmod(dirs[i], info.Mode().Perm()&^0o222); err != nil {
			return err
		}
	}
	return nil
}
