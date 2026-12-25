// Package rec633lane drives the hosted proof of the celeris#633 recorder.
// Throwaway: it lives on a lane branch only.
package rec633lane

import (
	"os"
	"os/exec"
	"testing"
)

func lane(t *testing.T, mode string) {
	cmd := exec.Command("python3", "-I", "lane.py", mode)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v", mode, err)
	}
}

func TestRec633Proof(t *testing.T) { lane(t, "proof") }

func TestRec633AB(t *testing.T) { lane(t, "ab") }

func TestRec633Lint(t *testing.T) { lane(t, "lint") }
