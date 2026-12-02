package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The reviewed ci_gap: nothing scheduled surfaced a new kubeconform release, so
// the manifest gate could keep validating the repository with a 2023-era
// validator forever. Dependabot cannot close it - its docker ecosystem scans
// the repository build file and its github-actions ecosystem scans `uses:`
// steps, while the validator is an image named inside a `run:` step - so the
// repository ships a routine of its own:
//
//   - .github/workflows/kubeconform-freshness.yml runs weekly (and on demand),
//   - .github/scripts/kubeconform_freshness.sh compares the declared
//     kubeconformVersion with the latest published upstream release and fails
//     when they differ, failing closed when the feed cannot be read.
//
// Both halves are asserted here without the network: the workflow's schedule
// and its reference to the script are read from the file, and the script is
// executed against a stub `curl` on PATH, so a deleted routine, a dropped
// schedule or an inverted comparison fails `go test -count=1 ./...` instead of
// only being noticed on the weekly run.

const (
	// kubeconformFreshnessWorkflow is the scheduled job that runs the routine.
	kubeconformFreshnessWorkflow = ".github/workflows/kubeconform-freshness.yml"

	// kubeconformFreshnessScript is the comparison the job runs.
	kubeconformFreshnessScript = ".github/scripts/kubeconform_freshness.sh"
)

// TestKubeconformFreshnessRoutineScheduled holds the workflow to the shape the
// routine needs: it must be scheduled (a pull-request-only job would never fire
// on its own), it must be dispatchable by hand, and its step must actually run
// the comparison script. The script must name the pin declaration, so a routine
// that stops reading kubeconformVersion is caught here rather than passing by
// comparing nothing.
func TestKubeconformFreshnessRoutineScheduled(t *testing.T) {
	data, err := os.ReadFile(kubeconformFreshnessWorkflow)
	if err != nil {
		t.Fatalf("%s is missing: %v; the pinned kubeconform validator has no scheduled check, so a published release ages silently", kubeconformFreshnessWorkflow, err)
	}
	workflow := string(data)
	for _, want := range []string{"schedule:", "cron:", "workflow_dispatch:", kubeconformFreshnessScript} {
		if !strings.Contains(workflow, want) {
			t.Errorf("%s does not contain %q: the validator-freshness routine would not run (or would not run the comparison), so a stale kubeconform pin is never surfaced", kubeconformFreshnessWorkflow, want)
		}
	}

	script, err := os.ReadFile(kubeconformFreshnessScript)
	if err != nil {
		t.Fatalf("%s is missing: %v; the freshness job would run nothing", kubeconformFreshnessScript, err)
	}
	for _, want := range []string{"kubeconformVersion", "kubeconform_pin_test.go", "/releases/latest", "exit 1"} {
		if !strings.Contains(string(script), want) {
			t.Errorf("%s does not contain %q, so the comparison does not read the declared version, the upstream release, or cannot fail", kubeconformFreshnessScript, want)
		}
	}
}

// TestKubeconformFreshnessScriptComparison runs the routine against a stub
// release feed. It covers the outcomes that decide whether the check is worth
// anything: the shipped declaration matching the current release passes, a
// newer release fails and names both versions, an unreadable feed fails closed
// instead of reading as "up to date", and a removed declaration fails rather
// than comparing an empty string.
func TestKubeconformFreshnessScriptComparison(t *testing.T) {
	shippedPin, err := os.ReadFile("kubeconform_pin_test.go")
	if err != nil {
		t.Fatalf("%v: the routine's declaration cannot be read", err)
	}
	currentURL := "https://github.com/yannh/kubeconform/releases/tag/" + kubeconformVersion
	newerURL := "https://github.com/yannh/kubeconform/releases/tag/v99.0.0"
	notAReleaseURL := "https://github.com/yannh/kubeconform/releases/latest"

	stubPrintsURL := "#!/bin/sh\nprintf '%s\\n' \"$FAKE_CURL_URL\"\n"
	stubFails := "#!/bin/sh\nexit 6\n"

	pin := "package main\n\nconst kubeconformVersion = \"" + kubeconformVersion + "\"\n"

	cases := []struct {
		name      string
		pin       string
		stub      string
		url       string
		wantFail  bool
		wantIn    []string
		wantNotIn []string
	}{
		{
			name:      "shipped declaration matches the current release",
			pin:       string(shippedPin),
			stub:      stubPrintsURL,
			url:       currentURL,
			wantIn:    []string{"current"},
			wantNotIn: []string{"bump kubeconformVersion"},
		},
		{
			name:     "newer release published upstream",
			pin:      pin,
			stub:     stubPrintsURL,
			url:      newerURL,
			wantFail: true,
			wantIn:   []string{kubeconformVersion, "v99.0.0", "bump kubeconformVersion"},
		},
		{
			name:     "release feed unreadable",
			pin:      pin,
			stub:     stubFails,
			wantFail: true,
			wantIn:   []string{"could not read the latest kubeconform release"},
		},
		{
			name:     "feed redirects to something that is not a release tag",
			pin:      pin,
			stub:     stubPrintsURL,
			url:      notAReleaseURL,
			wantFail: true,
			wantIn:   []string{"could not read a vX.Y.Z release tag"},
		},
		{
			name:     "declaration removed",
			pin:      "package main\n",
			stub:     stubPrintsURL,
			url:      currentURL,
			wantFail: true,
			wantIn:   []string{"no kubeconformVersion declaration"},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runKubeconformFreshnessScript(t, tt.pin, tt.stub, tt.url)
			if tt.wantFail {
				if err == nil {
					t.Fatalf("freshness routine passed, want a failure; a stale or unreadable pin must never read as current:\n%s", out)
				}
			} else if err != nil {
				t.Fatalf("freshness routine failed on the current release: %v\n%s", err, out)
			}
			for _, want := range tt.wantIn {
				if !strings.Contains(out, want) {
					t.Errorf("output does not contain %q:\n%s", want, out)
				}
			}
			for _, notWant := range tt.wantNotIn {
				if strings.Contains(out, notWant) {
					t.Errorf("output unexpectedly contains %q:\n%s", notWant, out)
				}
			}
		})
	}
}

// runKubeconformFreshnessScript executes the shipped script over pin with a stub
// `curl` first on PATH, so the routine is tested end to end without the network.
// The stub feed answers with stub and reports url as curl's effective URL.
func runKubeconformFreshnessScript(t *testing.T, pin, stub, url string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash in this environment, so the freshness routine cannot be executed here; native CI runs it on ubuntu-latest")
	}
	for _, tool := range []string{"sed", "head"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s in this environment, so the freshness routine cannot be executed here; native CI runs it on ubuntu-latest", tool)
		}
	}

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	pinPath := filepath.Join(dir, "kubeconform_pin_test.go")
	if err := os.WriteFile(pinPath, []byte(pin), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", kubeconformFreshnessScript, pinPath)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_CURL_URL="+url,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
