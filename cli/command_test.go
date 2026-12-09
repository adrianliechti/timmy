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
		{[]string{"cluster", "--help"}, "Usage: mytool container cluster COMMAND"},
		{[]string{"cluster", "run", "--help"}, "mytool container cluster run [OPTIONS]"},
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
	// Commands that have moved say where to.
	for args, want := range map[string]string{
		"unknown": "mytool container COMMAND", "pull alpine": "mytool container image pull", "rmi alpine": "mytool container image delete",
		"login": "mytool container registry login", "image prune": "mytool container image COMMAND", "registry list": "mytool container registry COMMAND",
		"logout": "mytool container registry logout", "volume unknown": "mytool container volume COMMAND",
		"compose up": "mytool container compose run", "compose down": "run, build, pull, images or config",
	} {
		if err := cmd.Run(t.Context(), strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: unexpected error: %v", args, err)
		}
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Error("expected the error to be returned to the parent")
	}
}
