package version

import (
	"os/exec"
	"strings"
	"testing"
)

func TestFormat(t *testing.T) {
	tests := []struct {
		name     string
		revision string
		modified bool
		want     string
	}{
		{name: "no sha", want: "1.1.0+unknown"},
		{name: "no sha dirty", modified: true, want: "1.1.0+unknown"},
		{name: "sha", revision: "abc", want: "1.1.0+abc"},
		{name: "sha dirty", revision: "abc", modified: true, want: "1.1.0+abc.dirty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Format("1.1.0", tt.revision, tt.modified)
			if got != tt.want {
				t.Fatalf("Format() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStringUsesBase(t *testing.T) {
	got := String()
	if got != Base && !strings.HasPrefix(got, Base+"+") {
		t.Fatalf("String() = %q, want %s or %s+…", got, Base, Base)
	}
}

func TestVersionScript(t *testing.T) {
	cmd := exec.Command("sh", "scripts/version.sh")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("version.sh: %v", err)
	}
	got := strings.TrimSpace(string(out))
	if strings.Contains(got, "\n") || strings.ContainsAny(got, " \t") {
		t.Fatalf("version %q has whitespace", got)
	}
	if got != Base && !strings.HasPrefix(got, Base+"+") {
		t.Fatalf("version.sh printed %q, want %s or %s+…", got, Base, Base)
	}
}
