/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package machoplist

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/defilantech/llmkube/pkg/metaljoin"
)

// The metal-agent formula (#2753) is rendered by hack/publish-homebrew-formula.sh
// from the archive GoReleaser builds for the cask. These tests pin it to that
// archive and to what llmkube metal join --service brew expects of it: the
// formula's name, the binary it installs, and the config file its service
// block passes to the agent.

const formulaTestVersion = "0.12.0"

type goreleaserArchive struct {
	ID           string   `json:"id"`
	IDs          []string `json:"ids"`
	NameTemplate string   `json:"name_template"`
}

// renderAgentFormula runs the publish script's dry run for the agent formula
// with a checksums file that has a distinct sha256 for every archive, and
// returns the formula and the sha256 it should carry per darwin arch.
func renderAgentFormula(t *testing.T, archive func(arch string) string) (string, map[string]string) {
	t.Helper()
	shas := map[string]string{}
	archives := []string{
		"LLMKube_" + formulaTestVersion + "_darwin_arm64.tar.gz",
		"LLMKube_" + formulaTestVersion + "_darwin_amd64.tar.gz",
		"LLMKube_" + formulaTestVersion + "_linux_arm64.tar.gz",
		"LLMKube_" + formulaTestVersion + "_linux_amd64.tar.gz",
		archive("arm64"), archive("amd64"),
	}
	lines := make([]string, 0, len(archives))
	for i, name := range archives {
		sha := fmt.Sprintf("%064x", i+1)
		shas[name] = sha
		lines = append(lines, sha+"  "+name)
	}
	checksums := filepath.Join(t.TempDir(), "checksums.txt")
	if err := os.WriteFile(checksums, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot, formulaScript), formulaTestVersion, checksums)
	cmd.Env = append(os.Environ(), "DRY_RUN=1", "DRY_RUN_FORMULA="+metaljoin.BrewFormula)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", formulaScript, err, out)
	}
	return string(out), map[string]string{"arm64": shas[archive("arm64")], "amd64": shas[archive("amd64")]}
}

// agentArchiveName renders the metal-agent archive's name_template for a
// darwin arch, the way GoReleaser does for the release this repo publishes.
func agentArchiveName(t *testing.T) func(arch string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		ProjectName string              `json:"project_name"`
		Archives    []goreleaserArchive `json:"archives"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	project := cfg.ProjectName
	if project == "" {
		// GoReleaser's default: the GitHub repository's name.
		project = "LLMKube"
	}
	var tmpl string
	for _, a := range cfg.Archives {
		if a.ID == caskBuildID {
			tmpl = a.NameTemplate
		}
	}
	if tmpl == "" {
		t.Fatalf("no archive %q with a name_template in .goreleaser.yaml", caskBuildID)
	}
	return func(arch string) string {
		name := strings.NewReplacer("{{ .ProjectName }}", project, "{{ .Version }}", formulaTestVersion,
			"{{ .Os }}", "darwin", "{{ .Arch }}", arch).Replace(tmpl)
		if strings.Contains(name, "{{") {
			t.Fatalf("archive name_template %q has a field this test does not render", tmpl)
		}
		return name + ".tar.gz"
	}
}

// TestFormulaInstallsTheCaskArchive checks the formula downloads the
// metal-agent archive GoReleaser publishes for each darwin arch, with that
// archive's checksum, and installs the build's binary from it.
func TestFormulaInstallsTheCaskArchive(t *testing.T) {
	archive := agentArchiveName(t)
	formula, shas := renderAgentFormula(t, archive)
	cfg, cask := loadCaskConfig(t)

	if !strings.HasPrefix(formula, "class LlmkubeMetalAgent < Formula\n") {
		t.Errorf("formula class is not the one Homebrew derives from %q:\n%s", metaljoin.BrewFormula, formula)
	}
	gh := cfg.Release.GitHub
	for _, arch := range []string{"arm64", "amd64"} {
		url := fmt.Sprintf(`url "https://github.com/%s/%s/releases/download/v%s/%s"`, gh.Owner, gh.Name,
			formulaTestVersion, archive(arch))
		if !strings.Contains(formula, url+"\n    sha256 \""+shas[arch]+"\"") {
			t.Errorf("formula does not download %s with its sha256 %s:\n%s", url, shas[arch], formula)
		}
	}
	if want := `bin.install "` + cask.Binaries[0] + `"`; !strings.Contains(formula, want) {
		t.Errorf("formula does not %s, the binary the cask installs:\n%s", want, formula)
	}
	if !strings.Contains(formula, `depends_on "llama.cpp"`) || strings.Contains(formula, `depends_on "defilantech/`) {
		t.Errorf("formula should depend on llama.cpp and on nothing from the tap, which Homebrew refuses untrusted:\n%s",
			formula)
	}

	script, err := os.ReadFile(filepath.Join(repoRoot, formulaScript))
	if err != nil {
		t.Fatal(err)
	}
	if want := "Formula/" + metaljoin.BrewFormula + ".rb"; !strings.Contains(string(script), want) {
		t.Errorf("%s does not publish %s", formulaScript, want)
	}
}

// TestFormulaServiceRunsTheAgentWithJoinsConfig checks the service block
// brew services runs: the formula's binary with --config at the file join
// --service brew writes, restarted when it exits with an error.
func TestFormulaServiceRunsTheAgentWithJoinsConfig(t *testing.T) {
	formula, _ := renderAgentFormula(t, agentArchiveName(t))
	_, cask := loadCaskConfig(t)

	configUnderEtc, ok := strings.CutPrefix(metaljoin.BrewConfigFile, "etc/")
	if !ok {
		t.Fatalf("metaljoin.BrewConfigFile %q is not under the prefix's etc", metaljoin.BrewConfigFile)
	}
	run := `run [opt_bin/"` + cask.Binaries[0] + `", "--config", etc/"` + configUnderEtc + `"]`
	for _, want := range []string{"service do", run, "keep_alive successful_exit: false", "llmkube metal join",
		"--service brew", "--system"} {
		if !strings.Contains(formula, want) {
			t.Errorf("formula lacks %q:\n%s", want, formula)
		}
	}
}
