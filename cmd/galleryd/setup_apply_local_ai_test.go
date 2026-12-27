package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupApplyHelpExplainsOptionalCPUResourcesWithoutHostAccess(t *testing.T) {
	var output bytes.Buffer
	if err := runSetupApplyWithDependencies([]string{"--help"}, &output, &bytes.Buffer{}, setupApplyDependencies{}); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"--release-dir", "local-ai", "1.8 GB", "3 GB", "4 GiB"} {
		if !strings.Contains(output.String(), value) {
			t.Fatalf("help omitted %q", value)
		}
	}
}

func TestSetupApplyLocalAIChoiceIsPassedToAdmissionAndReported(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var received bool
		dependencies := testSetupApplyDependencies(func(_ context.Context, options setupapply.InitialOptions, _ string) (setupapply.InitialPlan, setupapply.InitialReleaseAdmissionResult, error) {
			received = options.LocalAI
			options.ReleaseTrustKeyID = "release-derived-from-signature"
			plan, err := setupapply.BuildInitialPlan(options)
			return plan, setupapply.InitialReleaseAdmissionResult{Status: setupapply.InitialReleaseAdmissionStatusAdmitted}, err
		})
		dependencies.apply = func(_ context.Context, plan setupapply.InitialPlan, _ string) (setupapply.InitialApplyResult, error) {
			if plan.Authority.Installation.LocalAI != enabled {
				t.Fatal("sealed local AI choice differs")
			}
			result := completedSetupApplyResult()
			if enabled {
				result.LocalAI = setupapply.InitialApplyStageCompleted
			}
			return result, nil
		}
		args := append(validSetupApplyArguments(), "--json")
		if enabled {
			args = append(args, "--local-ai")
		}
		var output bytes.Buffer
		if err := runSetupApplyWithDependencies(args, &output, &bytes.Buffer{}, dependencies); err != nil {
			t.Fatal(err)
		}
		want := `"local_ai":"not_applicable"`
		if enabled {
			want = `"local_ai":"completed"`
		}
		if received != enabled || !strings.Contains(output.String(), want) {
			t.Fatal("local AI choice or stage was lost")
		}
	}
}
