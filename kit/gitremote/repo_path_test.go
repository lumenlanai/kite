package gitremote

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRepoPathForCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/repo_path_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Input, Type, Base, Path, Problem string
		SSHForm                          bool
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Input, func(t *testing.T) {
			path, problem, sshForm := RepoPathFor(c.Input, c.Type, c.Base)
			if path != c.Path || problem != c.Problem || sshForm != c.SSHForm {
				t.Errorf("RepoPathFor = (%q, %q, %t), want (%q, %q, %t)", path, problem, sshForm, c.Path, c.Problem, c.SSHForm)
			}
			if got := CarriesRepoCredentials(c.Input); got != (c.Problem == RepoPathCredentials) {
				t.Errorf("CarriesRepoCredentials = %t for problem %q", got, c.Problem)
			}
		})
	}
}
