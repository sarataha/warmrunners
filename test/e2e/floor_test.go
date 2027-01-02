//go:build e2e
// +build e2e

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

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/sarataha/warmrunners/test/utils"
)

const (
	// runnerSetCRDURL is ARC's own CRD, so the API server checks our writes
	// against the real schema. ARC itself is not installed: the runner set stays
	// inert, and the only writer of its floor is the controller under test.
	runnerSetCRDURL = "https://raw.githubusercontent.com/actions/actions-runner-controller/" +
		"gha-runner-scale-set-0.15.1/charts/gha-runner-scale-set-controller/crds/" +
		"actions.github.com_autoscalingrunnersets.yaml"

	runnerSetCRD    = "crd/autoscalingrunnersets.actions.github.com"
	floorNamespace  = "warm-floor-e2e"
	floorPolicy     = "warmrunnerpolicy/floor"
	floorRunnerSet  = "autoscalingrunnerset/runners"
	floorCooldown   = time.Minute
	minRunnersField = "minRunners"
)

// floorManifest is a runner set capped at 5 and a policy allowed to ask for 10.
// The two windows cover every minute of every day between them, because a
// window's last minute is excluded and those minutes fall at different times.
// Named zones also prove the image ships time zone data. The predictor and
// activity signals are off so the schedule alone decides the floor.
const floorManifest = `
apiVersion: actions.github.com/v1alpha1
kind: AutoscalingRunnerSet
metadata: {name: runners, namespace: warm-floor-e2e}
spec:
  githubConfigUrl: https://github.com/sarataha/warmrunners
  githubConfigSecret: unused
  minRunners: 0
  maxRunners: 5
  template:
    spec:
      containers: [{name: runner, image: ghcr.io/actions/actions-runner:latest}]
---
apiVersion: autoscaling.warmrunners.io/v1alpha1
kind: WarmRunnerPolicy
metadata: {name: floor, namespace: warm-floor-e2e}
spec:
  github:
    owner: sarataha
    repository: warmrunners
    labels: [self-hosted, warm-floor-e2e]
    auth: {secretRef: {name: gh-token, key: token}}
  target: {arc: {runnerSet: {name: runners, namespace: warm-floor-e2e}}}
  floor: {min: 0, max: 10}
  schedule:
  - {days: [Mon, Tue, Wed, Thu, Fri, Sat, Sun], from: "00:00", to: "23:59", tz: Asia/Tokyo, base: 3}
  - {days: [Mon, Tue, Wed, Thu, Fri, Sat, Sun], from: "00:00", to: "23:59", tz: America/New_York, base: 3}
  queueRule: {pollInterval: 10s, cooldown: 1m}
  predictor: {enabled: false}
  activity: {enabled: false}
`

// floorSpecs checks the one thing the operator exists to do: move minRunners on
// a live runner set. Each spec continues from the floor the previous one left.
func floorSpecs() {
	var specBefore map[string]any
	var installedCRD bool

	BeforeAll(func() {
		Expect(os.Getenv("GITHUB_TOKEN")).NotTo(BeEmpty(),
			"GITHUB_TOKEN must be able to read Actions runs: the controller polls the real GitHub API")

		// Deleting a CRD deletes every object of its kind, so leave one alone that
		// was here before us.
		found, err := utils.Run(exec.Command("kubectl", "get", runnerSetCRD, "--ignore-not-found", "-o", "name"))
		Expect(err).NotTo(HaveOccurred())
		if found == "" {
			By("installing ARC's AutoscalingRunnerSet CRD")
			installedCRD = true
			// Server-side, because the CRD is too large for the last-applied annotation.
			kubectl("apply", "--server-side", "-f", runnerSetCRDURL)
			// Retried, because kubectl wait fails at once on a CRD that has no status yet.
			Eventually(func() error {
				_, err := utils.Run(exec.Command("kubectl", "wait", "--for=condition=Established",
					"--timeout=5s", runnerSetCRD))
				return err
			}).Should(Succeed())
		}

		By("creating a runner set and a policy that targets it")
		kubectl("create", "namespace", floorNamespace)
		applyToken(os.Getenv("GITHUB_TOKEN"))
		apply(floorManifest)
		specBefore = runnerSetSpec(Default)
	})

	AfterAll(func() {
		// Before the controller's CRDs go, so nothing is left to reconcile.
		_, _ = utils.Run(exec.Command("kubectl", "delete", "namespace", floorNamespace, "--ignore-not-found"))
		if installedCRD {
			_, _ = utils.Run(exec.Command("kubectl", "delete", runnerSetCRD, "--ignore-not-found"))
		}
	})

	AfterEach(func() {
		if CurrentSpecReport().Failed() {
			out, _ := utils.Run(exec.Command("kubectl", "-n", floorNamespace, "get",
				floorPolicy, floorRunnerSet, "-o", "yaml"))
			_, _ = fmt.Fprintf(GinkgoWriter, "Policy and runner set:\n%s\n", out)
		}
	})

	It("raises minRunners to the scheduled base", func() {
		expectFloor(3)
		Eventually(policyStatus("appliedFloor")).Should(Equal("3"))
	})

	It("stops at the runner set's own maximum", func() {
		setBase(8)
		expectFloor(5)
	})

	It("writes nothing during a dry run", func() {
		patchPolicy(`{"spec":{"dryRun":true}}`)
		setBase(1)
		Eventually(policyStatus("desiredFloor")).Should(Equal("1"))
		expectFloorHeld(5, 15*time.Second)
		Expect(policyStatus("appliedFloor")()).To(Equal("5"))
	})

	It("lowers the floor, then holds the next decrease for the cooldown", func() {
		patchPolicy(`{"spec":{"dryRun":false}}`)
		expectFloor(1)
		// The cooldown starts once the controller has saved the decrease.
		Eventually(policyStatus("appliedFloor")).Should(Equal("1"))

		setBase(0)
		expectFloorHeld(1, floorCooldown/3)
		expectFloor(0)
	})

	It("holds the floor while GitHub can't be read", func() {
		demandAvailable := policyStatus(`conditions[?(@.type=="DemandSourceAvailable")].status`)
		applyToken("not-a-real-token")
		Eventually(demandAvailable).Should(Equal("False"))

		setBase(4)
		Eventually(policyStatus("desiredFloor")).Should(Equal("4"))
		expectFloorHeld(0, 15*time.Second)

		applyToken(os.Getenv("GITHUB_TOKEN"))
		expectFloor(4)
	})

	It("changes no other field on the runner set", func() {
		specAfter := runnerSetSpec(Default)
		delete(specBefore, minRunnersField)
		delete(specAfter, minRunnersField)
		Expect(specAfter).To(Equal(specBefore))
	})
}

// kubectl runs kubectl and fails the spec if it does.
func kubectl(args ...string) {
	GinkgoHelper()
	_, err := utils.Run(exec.Command("kubectl", args...))
	Expect(err).NotTo(HaveOccurred())
}

// apply sends the manifest over stdin, so a token in it never reaches the log.
func apply(manifest string) {
	GinkgoHelper()
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	Expect(err).NotTo(HaveOccurred())
}

func applyToken(token string) {
	GinkgoHelper()
	apply(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: gh-token, namespace: %s}
stringData: {token: %q}
`, floorNamespace, token))
}

func patchPolicy(patch string, flags ...string) {
	GinkgoHelper()
	if len(flags) == 0 {
		flags = []string{"--type=merge"}
	}
	kubectl(append([]string{"-n", floorNamespace, "patch", floorPolicy, "-p", patch}, flags...)...)
}

// setBase changes the scheduled base in both windows.
func setBase(base int) {
	GinkgoHelper()
	patchPolicy(fmt.Sprintf(`[{"op":"replace","path":"/spec/schedule/0/base","value":%d},`+
		`{"op":"replace","path":"/spec/schedule/1/base","value":%d}]`, base, base), "--type=json")
}

func runnerSetSpec(g Gomega) map[string]any {
	out, err := utils.Run(exec.Command("kubectl", "-n", floorNamespace, "get", floorRunnerSet, "-o", "json"))
	g.Expect(err).NotTo(HaveOccurred())
	var set struct {
		Spec map[string]any `json:"spec"`
	}
	g.Expect(json.Unmarshal([]byte(out), &set)).To(Succeed())
	return set.Spec
}

// liveFloor reads minRunners from the runner set itself, not from the policy's
// status, which is only the controller's own account of what it did.
func liveFloor(g Gomega) any {
	return runnerSetSpec(g)[minRunnersField]
}

// expectFloor waits for minRunners to reach want, and logs that it did.
func expectFloor(want int) {
	GinkgoHelper()
	Eventually(liveFloor).Should(BeEquivalentTo(want))
	By(fmt.Sprintf("minRunners reached %d", want))
}

// expectFloorHeld checks that minRunners stays at want, and logs that it did.
func expectFloorHeld(want int, d time.Duration) {
	GinkgoHelper()
	Consistently(liveFloor, d, time.Second).Should(BeEquivalentTo(want))
	By(fmt.Sprintf("minRunners stayed at %d for %s", want, d))
}

// policyStatus returns a poller for one status field. Kubernetes omits zero
// values, so a field at 0 reads as an empty string.
func policyStatus(path string) func() (string, error) {
	return func() (string, error) {
		return utils.Run(exec.Command("kubectl", "-n", floorNamespace, "get", floorPolicy,
			"-o", fmt.Sprintf("jsonpath={.status.%s}", path)))
	}
}
