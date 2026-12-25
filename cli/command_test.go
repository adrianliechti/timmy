package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/adrianliechti/timmy/cli"
)

func TestEmbeddedCommandHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cmd := cli.Command{Name: "mytool container", Stdout: &stdout, Stderr: &stderr}
	for _, tc := range []struct {
		args  []string
		usage string
	}{
		{[]string{"help"}, "Usage: mytool container COMMAND"},
		{[]string{"help", "i", "ls"}, "Usage: mytool container image list [OPTIONS]"},
		{[]string{"help", "compose", "run"}, "Usage: mytool container compose run [OPTIONS]"},
		{[]string{"build", "--help"}, "mytool container build [OPTIONS] [CONTEXT]"},
		{[]string{"run", "--help"}, "mytool container run [OPTIONS] IMAGE"},
		{[]string{"image"}, "Usage: mytool container image COMMAND"},
		{[]string{"i", "--help"}, "Usage: mytool container image COMMAND"},
		{[]string{"image", "pull", "--help"}, "mytool container image pull [OPTIONS] REFERENCE"},
		{[]string{"image", "ls", "--help"}, "mytool container image list [OPTIONS]"},
		{[]string{"image", "rm", "--help"}, "mytool container image delete [OPTIONS] [IMAGE...]"},
		{[]string{"registry", "--help"}, "mytool container registry COMMAND"},
		{[]string{"r", "login", "--help"}, "mytool container registry login [OPTIONS]"},
		{[]string{"registry", "logout", "--help"}, "mytool container registry logout [REGISTRY]"},
		{[]string{"image", "inspect", "--help"}, "mytool container image inspect IMAGE"},
		{[]string{"volume"}, "Usage: mytool container volume COMMAND"},
		{[]string{"v", "rm", "--help"}, "mytool container volume delete [OPTIONS] [NAME...]"},
		{[]string{"compose", "--help"}, "Usage: mytool container compose [OPTIONS] COMMAND"},
		{[]string{"compose", "run", "--help"}, "mytool container compose run [OPTIONS] [SERVICE...]"},
		{[]string{"compose", "-f", "missing.yaml", "images", "--help"}, "mytool container compose images"},
	} {
		stdout.Reset()
		if err := cmd.Run(t.Context(), tc.args); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stdout.String(), tc.usage) || strings.Contains(stdout.String(), "timmy") || stderr.Len() != 0 {
			t.Errorf("help for %v: stdout %q, stderr %q", tc.args, &stdout, &stderr)
		}
	}
	stdout.Reset()
	for args, want := range map[string]string{
		"unknown":        "mytool container COMMAND",
		"pull alpine":    "mytool container COMMAND",
		"rmi alpine":     "mytool container COMMAND",
		"login":          "mytool container COMMAND",
		"logout":         "mytool container COMMAND",
		"image prune":    "mytool container image COMMAND",
		"registry list":  "mytool container registry COMMAND",
		"volume unknown": "mytool container volume COMMAND",
		"compose up":     "mytool container compose [OPTIONS] COMMAND",
		"compose down":   "mytool container compose [OPTIONS] COMMAND",
	} {
		if err := cmd.Run(t.Context(), strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: unexpected error: %v", args, err)
		}
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Error("expected the error to be returned to the parent")
	}
}

func TestRunCompletionStopsAtImage(t *testing.T) {
	var out bytes.Buffer
	cmd := cli.Command{Stdout: &out}
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"run", "-it", "--work"}, "--workdir\n"},
		{[]string{"run", "-it", "alpine", "--work"}, ""},
		{[]string{"run", "--", "--work"}, ""},
	} {
		out.Reset()
		args := append([]string{"completion", "--query", "--"}, tc.words...)
		if err := cmd.Run(t.Context(), args); err != nil || out.String() != tc.want {
			t.Errorf("completion for %q: %q, %v", tc.words, out.String(), err)
		}
	}
}
