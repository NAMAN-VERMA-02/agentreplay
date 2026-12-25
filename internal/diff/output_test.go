package diff

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOutputYAMLBlockWhitespace(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		answer   string
		wantPass bool
	}{
		{"exact ignores surrounding whitespace", "exact", "  Done.\n", true},
		{"exact rejects different text", "exact", "Not done.", false},
		{"contains matches a block without its final newline", "contains", "Result: Done.", true},
		{"contains rejects missing text", "contains", "Result: Waiting.", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "policy.yaml")
			policy := "output:\n  mode: " + tt.mode + "\n  expected:\n    - |\n      Done.\n"
			if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
				t.Fatal(err)
			}
			p, err := LoadPolicy(path)
			if err != nil {
				t.Fatal(err)
			}
			check, _ := output(p.Output, "", tt.answer)
			if check.Pass != tt.wantPass {
				t.Fatalf("pass = %v, want %v: %s", check.Pass, tt.wantPass, check.Detail)
			}
		})
	}
}

func TestContainsWhitespaceOnlyExpectationRemainsLiteral(t *testing.T) {
	check, _ := output(Output{Mode: "contains", Expected: []string{"  "}}, "ignored", "Done.")
	if check.Pass {
		t.Fatal("whitespace-only expectation must not match every answer")
	}
}
