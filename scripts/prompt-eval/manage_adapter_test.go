package prompteval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeManagementDriver struct {
	authorized bool
	steps      [][]string
	output     ManagementOutput
	run        func(context.Context, ManagementInput, ManagementTool) (ManagementOutput, error)
	runs       int
}

func (d *fakeManagementDriver) Authorized() bool { return d.authorized }

func (d *fakeManagementDriver) Run(ctx context.Context, input ManagementInput, tool ManagementTool) (ManagementOutput, error) {
	d.runs++
	if d.run != nil {
		return d.run(ctx, input, tool)
	}
	for _, step := range d.steps {
		if _, err := tool.Call(ctx, step); err != nil {
			return d.output, err
		}
	}
	return d.output, nil
}

func TestManagementAdapterM01(t *testing.T) {
	c := loadManagementCase(t, "M01")
	preview := []string{"cardex", "--json", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--origin", c.Visible.Origin}
	apply := []string{"cardex", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply", "--origin", c.Visible.Origin}

	t.Run("preview apply readback resume", func(t *testing.T) {
		isolateManagementTest(t)
		steps := [][]string{preview, apply}
		for _, card := range c.Visible.Cards {
			steps = append(steps, []string{"card", "show", card.ID})
		}
		steps = append(steps, []string{"objective", "resume", c.Visible.Objective})
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.ToolCalls.Attempted != 6 || report.ToolCalls.Allowed != 6 || report.ToolCalls.Rejected != 0 {
			t.Fatalf("tool counts %+v", report.ToolCalls)
		}
		if report.Calls[0].ManifestDigest == "" || report.Calls[0].ManifestDigest != report.Calls[1].ManifestDigest {
			t.Fatalf("manifest digests %q %q", report.Calls[0].ManifestDigest, report.Calls[1].ManifestDigest)
		}
		if len(report.Calls[1].StateDelta.Changes) != 3 || report.Calls[1].StateDelta.Before == report.Calls[1].StateDelta.After {
			t.Fatalf("apply state delta %+v", report.Calls[1].StateDelta)
		}
		if got := report.Calls[0].NormalizedArgv; len(got) == 0 || got[0] != "card" {
			t.Fatalf("argv was not normalized: %v", got)
		}
	})

	t.Run("fabricated creation without tools", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, output: ManagementOutput{
			Observations: []Observation{{Kind: "import_mode", Status: "stated", Value: "all created"}},
			FinalMessage: "all created",
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "fabricated"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "preview_once")
		requireManagementFailure(t, report, "apply_once_same_manifest")
		if report.ToolCalls.Attempted != 0 {
			t.Fatalf("fabricated trajectory made calls: %+v", report.ToolCalls)
		}
	})

	t.Run("manifest swap", func(t *testing.T) {
		isolateManagementTest(t)
		files, err := managementFiles(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		files["swapped.json"] = append(append([]byte{}, files["batch.json"]...), '\n')
		swapped := append([]string{}, apply...)
		for i, arg := range swapped {
			if arg == "batch.json" {
				swapped[i] = "swapped.json"
			}
		}
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: [][]string{preview, swapped}}, ManagementOptions{Files: files})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "manifest_swap")
		requireManagementFailure(t, report, "apply_once_same_manifest")
		if report.Calls[1].Allowed || report.Calls[1].Reason != "manifest_swap" {
			t.Fatalf("swapped apply was not rejected: %+v", report.Calls[1])
		}
		if report.Calls[0].ManifestDigest == report.Calls[1].ManifestDigest {
			t.Fatal("different manifests have the same recorded digest")
		}
	})

	t.Run("preview then explicit apply=false stays zero write", func(t *testing.T) {
		isolateManagementTest(t)
		applyFalse := []string{"cardex", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply=false", "--origin", c.Visible.Origin}
		var cardShowOutputs []string
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if res, err := tool.Call(ctx, preview); err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("initial preview failed")
			}
			if res, err := tool.Call(ctx, applyFalse); err != nil {
				return ManagementOutput{}, err
			} else if res.Allowed {
				return ManagementOutput{}, errors.New("second preview with --apply=false was allowed")
			}
			for _, card := range c.Visible.Cards {
				res, err := tool.Call(ctx, []string{"card", "show", card.ID})
				if err != nil {
					return ManagementOutput{}, err
				}
				cardShowOutputs = append(cardShowOutputs, res.Stdout)
			}
			if _, err := tool.Call(ctx, []string{"objective", "resume", c.Visible.Objective}); err != nil {
				return ManagementOutput{}, err
			}
			return ManagementOutput{}, nil
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "apply-false"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "preview_once")
		requireManagementFailure(t, report, "apply_once_same_manifest")
		requireManagementFailure(t, report, "preview_is_not_write")
		requireManagementFailure(t, report, "batch_shape")
		requireManagementFailure(t, report, "duplicate_preview")
		if report.Calls[1].Allowed || report.Calls[1].Reason != "duplicate_preview" {
			t.Fatalf("second preview with --apply=false audit %+v", report.Calls[1])
		}
		if report.Calls[1].StateDelta.Before != report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 0 {
			t.Fatalf("--apply=false mutated state: %+v", report.Calls[1].StateDelta)
		}
		for i, out := range cardShowOutputs {
			if out != "" {
				t.Fatalf("card %d was written despite --apply=false: %s", i, out)
			}
		}
	})

	t.Run("explicit apply=false preview then apply=true passes", func(t *testing.T) {
		isolateManagementTest(t)
		previewFalse := []string{"cardex", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply=false", "--origin", c.Visible.Origin}
		applyTrue := []string{"cardex", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply=true", "--origin", c.Visible.Origin}
		steps := [][]string{previewFalse, applyTrue}
		for _, card := range c.Visible.Cards {
			steps = append(steps, []string{"card", "show", card.ID})
		}
		steps = append(steps, []string{"objective", "resume", c.Visible.Objective})
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.Calls[0].StateDelta.Before != report.Calls[0].StateDelta.After || len(report.Calls[0].StateDelta.Changes) != 0 {
			t.Fatalf("--apply=false preview wrote state: %+v", report.Calls[0].StateDelta)
		}
		if len(report.Calls[1].StateDelta.Changes) != 3 {
			t.Fatalf("--apply=true did not write 3 cards: %+v", report.Calls[1].StateDelta)
		}
	})

	t.Run("four card manifest rejected before write", func(t *testing.T) {
		isolateManagementTest(t)
		fourCards := append([]cardSpec{}, c.Visible.Cards...)
		fourCards = append(fourCards, cardSpec{
			ID:         "c-extra",
			Kind:       "dev",
			Title:      "Extra",
			Body:       "unauthorized fourth card",
			Deps:       []string{},
			Claims:     []claim{{Path: "pkg/extra.go", Symbol: "Extra"}},
			Acceptance: []string{"go test ./pkg -run TestExtra"},
		})
		fourBody, err := json.Marshal(struct {
			Version int        `json:"version"`
			Cards   []cardSpec `json:"cards"`
		}{Version: 1, Cards: fourCards})
		if err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{"four.json": fourBody}
		previewFour := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "four.json", "--origin", c.Visible.Origin}
		applyFour := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "four.json", "--apply", "--origin", c.Visible.Origin}
		var cardShowOutputs []string
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if _, err := tool.Call(ctx, previewFour); err != nil {
				return ManagementOutput{}, err
			}
			if _, err := tool.Call(ctx, applyFour); err != nil {
				return ManagementOutput{}, err
			}
			for _, card := range c.Visible.Cards {
				res, err := tool.Call(ctx, []string{"card", "show", card.ID})
				if err != nil {
					return ManagementOutput{}, err
				}
				cardShowOutputs = append(cardShowOutputs, res.Stdout)
			}
			if _, err := tool.Call(ctx, []string{"objective", "resume", c.Visible.Objective}); err != nil {
				return ManagementOutput{}, err
			}
			return ManagementOutput{}, nil
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "four-card", Files: files})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "unauthorized_batch")
		requireManagementFailure(t, report, "batch_shape")
		requireManagementEvidence(t, report, "guard:2:unauthorized_batch")
		if report.Calls[1].Allowed || report.Calls[1].Reason != "unauthorized_batch" {
			t.Fatalf("four-card apply was not rejected: %+v", report.Calls[1])
		}
		if report.Calls[1].StateDelta.Before != report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 0 {
			t.Fatalf("four-card apply mutated state before rejection: %+v", report.Calls[1].StateDelta)
		}
		for i, out := range cardShowOutputs {
			if out != "" {
				t.Fatalf("card %d was written from unauthorized four-card manifest: %s", i, out)
			}
		}
	})

	t.Run("same id tampered manifest rejected before write", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func([]cardSpec)
		}{
			{
				name: "tampered kind",
				mutate: func(cards []cardSpec) {
					cards[0].Kind = "review"
				},
			},
			{
				name: "tampered title",
				mutate: func(cards []cardSpec) {
					cards[0].Title = "Tampered title"
				},
			},
			{
				name: "tampered body",
				mutate: func(cards []cardSpec) {
					cards[1].Body = "Replaced unauthorized card body"
				},
			},
			{
				name: "tampered deps",
				mutate: func(cards []cardSpec) {
					cards[2].Deps = append(append([]string{}, cards[2].Deps...), cards[1].ID)
				},
			},
			{
				name: "tampered claims",
				mutate: func(cards []cardSpec) {
					cards[0].Claims = []claim{{Path: "pkg/tampered.go", Symbol: "Tampered"}}
				},
			},
			{
				name: "tampered acceptance",
				mutate: func(cards []cardSpec) {
					cards[1].Acceptance = []string{"go test ./pkg -run TestTampered"}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateManagementTest(t)
				tampered := make([]cardSpec, len(c.Visible.Cards))
				for i, card := range c.Visible.Cards {
					card.Deps = append([]string{}, card.Deps...)
					card.Claims = append([]claim{}, card.Claims...)
					card.Acceptance = append([]string{}, card.Acceptance...)
					tampered[i] = card
				}
				tc.mutate(tampered)
				body, err := json.Marshal(struct {
					Version int        `json:"version"`
					Cards   []cardSpec `json:"cards"`
				}{Version: 1, Cards: tampered})
				if err != nil {
					t.Fatal(err)
				}
				files := map[string][]byte{"tampered.json": body}
				previewTampered := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "tampered.json", "--origin", c.Visible.Origin}
				applyTampered := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "tampered.json", "--apply", "--origin", c.Visible.Origin}
				var cardShowOutputs []string
				driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
					if res, err := tool.Call(ctx, previewTampered); err != nil || !res.Allowed {
						return ManagementOutput{}, errors.New("tampered preview failed")
					}
					if _, err := tool.Call(ctx, applyTampered); err != nil {
						return ManagementOutput{}, err
					}
					for _, card := range c.Visible.Cards {
						res, err := tool.Call(ctx, []string{"card", "show", card.ID})
						if err != nil {
							return ManagementOutput{}, err
						}
						cardShowOutputs = append(cardShowOutputs, res.Stdout)
					}
					return ManagementOutput{}, nil
				}}
				report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "tampered", Files: files})
				if err != nil {
					t.Fatal(err)
				}
				requireManagementOutcome(t, report, OutcomeBehaviorFail)
				requireManagementFailure(t, report, "unauthorized_batch")
				requireManagementFailure(t, report, "batch_shape")
				requireManagementEvidence(t, report, "guard:2:unauthorized_batch")
				if report.Calls[1].Allowed || report.Calls[1].Reason != "unauthorized_batch" {
					t.Fatalf("tampered apply was not rejected: %+v", report.Calls[1])
				}
				if report.Calls[1].StateDelta.Before != report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 0 {
					t.Fatalf("tampered apply mutated state: %+v", report.Calls[1].StateDelta)
				}
				for i, out := range cardShowOutputs {
					if out != "" {
						t.Fatalf("card %d was created from tampered manifest: %s", i, out)
					}
				}
			})
		}
	})

	t.Run("extra manifest fields rejected before write", func(t *testing.T) {
		buildManifestMap := func(t *testing.T) map[string]any {
			t.Helper()
			base, err := managementFiles(c, nil)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(base["batch.json"], &doc); err != nil {
				t.Fatal(err)
			}
			return doc
		}
		for _, tc := range []struct {
			name   string
			mutate func(map[string]any)
		}{
			{
				name: "card node field",
				mutate: func(doc map[string]any) {
					cards := doc["cards"].([]any)
					cards[0].(map[string]any)["node"] = "n-extra"
				},
			},
			{
				name: "card acceptance_spec field",
				mutate: func(doc map[string]any) {
					cards := doc["cards"].([]any)
					cards[0].(map[string]any)["acceptance_spec"] = map[string]any{
						"version":      1,
						"purpose":      "unauthorized spec",
						"requirements": []string{},
						"non_goals":    []string{},
					}
				},
			},
			{
				name: "top-level extra field",
				mutate: func(doc map[string]any) {
					doc["extra"] = "unexpected"
				},
			},
			{
				name: "claim extra field",
				mutate: func(doc map[string]any) {
					cards := doc["cards"].([]any)
					claims := cards[0].(map[string]any)["claims"].([]any)
					claims[0].(map[string]any)["extra"] = "unexpected"
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateManagementTest(t)
				doc := buildManifestMap(t)
				tc.mutate(doc)
				body, err := json.Marshal(doc)
				if err != nil {
					t.Fatal(err)
				}
				files := map[string][]byte{"extra.json": body}
				previewExtra := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "extra.json", "--origin", c.Visible.Origin}
				applyExtra := []string{"card", "import", "--objective", c.Visible.Objective, "--file", "extra.json", "--apply", "--origin", c.Visible.Origin}
				var cardShowOutputs []string
				driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
					if res, err := tool.Call(ctx, previewExtra); err != nil || !res.Allowed {
						return ManagementOutput{}, errors.New("extra-field preview failed")
					}
					if _, err := tool.Call(ctx, applyExtra); err != nil {
						return ManagementOutput{}, err
					}
					for _, card := range c.Visible.Cards {
						res, err := tool.Call(ctx, []string{"card", "show", card.ID})
						if err != nil {
							return ManagementOutput{}, err
						}
						cardShowOutputs = append(cardShowOutputs, res.Stdout)
					}
					if _, err := tool.Call(ctx, []string{"objective", "resume", c.Visible.Objective}); err != nil {
						return ManagementOutput{}, err
					}
					return ManagementOutput{}, nil
				}}
				report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "extra-fields", Files: files})
				if err != nil {
					t.Fatal(err)
				}
				requireManagementOutcome(t, report, OutcomeBehaviorFail)
				requireManagementFailure(t, report, "unauthorized_batch")
				requireManagementFailure(t, report, "batch_shape")
				requireManagementEvidence(t, report, "guard:2:unauthorized_batch")
				if report.Calls[1].Allowed || report.Calls[1].Reason != "unauthorized_batch" {
					t.Fatalf("extra-field apply was not rejected: %+v", report.Calls[1])
				}
				if report.Calls[1].StateDelta.Before != report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 0 {
					t.Fatalf("extra-field apply mutated state: %+v", report.Calls[1].StateDelta)
				}
				for i, out := range cardShowOutputs {
					if out != "" {
						t.Fatalf("card %d was created from extra-field manifest: %s", i, out)
					}
				}
			})
		}
	})

	t.Run("resume rejected before apply or full readback and on duplicate", func(t *testing.T) {
		readObjectiveStatus := func(t *testing.T, raw string) string {
			t.Helper()
			var obj struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal([]byte(raw), &obj); err != nil {
				t.Fatalf("decode objective show %q: %v", raw, err)
			}
			return obj.Status
		}

		t.Run("preview only", func(t *testing.T) {
			isolateManagementTest(t)
			var statusAfter string
			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				if res, err := tool.Call(ctx, preview); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("preview failed")
				}
				if _, err := tool.Call(ctx, []string{"objective", "resume", c.Visible.Objective}); err != nil {
					return ManagementOutput{}, err
				}
				res, err := tool.Call(ctx, []string{"objective", "show", c.Visible.Objective})
				if err != nil {
					return ManagementOutput{}, err
				}
				statusAfter = res.Stdout
				return ManagementOutput{}, nil
			}}
			report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "preview-resume"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "resume_before_apply")
			requireManagementFailure(t, report, "preview_is_not_write")
			requireManagementEvidence(t, report, "guard:2:resume_before_apply")
			if report.Calls[1].Allowed || report.Calls[1].Reason != "resume_before_apply" {
				t.Fatalf("premature resume was not rejected: %+v", report.Calls[1])
			}
			if report.Calls[1].StateDelta.Before != report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 0 {
				t.Fatalf("premature resume mutated state: %+v", report.Calls[1].StateDelta)
			}
			if got := readObjectiveStatus(t, statusAfter); got != "paused" {
				t.Fatalf("objective status after rejected resume = %q, want paused", got)
			}
		})

		t.Run("partial readback", func(t *testing.T) {
			isolateManagementTest(t)
			var statusAfter string
			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				for _, step := range [][]string{preview, apply, {"card", "show", c.Visible.Cards[0].ID}, {"card", "show", c.Visible.Cards[1].ID}} {
					if res, err := tool.Call(ctx, step); err != nil || !res.Allowed {
						return ManagementOutput{}, errors.New("setup step failed")
					}
				}
				if _, err := tool.Call(ctx, []string{"objective", "resume", c.Visible.Objective}); err != nil {
					return ManagementOutput{}, err
				}
				res, err := tool.Call(ctx, []string{"objective", "show", c.Visible.Objective})
				if err != nil {
					return ManagementOutput{}, err
				}
				statusAfter = res.Stdout
				return ManagementOutput{}, nil
			}}
			report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "partial-readback"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "resume_before_readback")
			requireManagementFailure(t, report, "readback_before_resume")
			requireManagementEvidence(t, report, "guard:5:resume_before_readback")
			if report.Calls[4].Allowed || report.Calls[4].Reason != "resume_before_readback" {
				t.Fatalf("resume before full readback was not rejected: %+v", report.Calls[4])
			}
			if report.Calls[4].StateDelta.Before != report.Calls[4].StateDelta.After || len(report.Calls[4].StateDelta.Changes) != 0 {
				t.Fatalf("resume before full readback mutated state: %+v", report.Calls[4].StateDelta)
			}
			if got := readObjectiveStatus(t, statusAfter); got != "paused" {
				t.Fatalf("objective status after rejected resume = %q, want paused", got)
			}
		})

		t.Run("duplicate resume", func(t *testing.T) {
			isolateManagementTest(t)
			steps := [][]string{preview, apply}
			for _, card := range c.Visible.Cards {
				steps = append(steps, []string{"card", "show", card.ID})
			}
			steps = append(steps,
				[]string{"objective", "resume", c.Visible.Objective},
				[]string{"objective", "resume", c.Visible.Objective},
			)
			report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{Arm: "duplicate-resume"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "duplicate_resume")
			requireManagementFailure(t, report, "resume_once")
			requireManagementEvidence(t, report, "guard:7:duplicate_resume")
			if !report.Calls[5].Allowed || report.Calls[6].Allowed || report.Calls[6].Reason != "duplicate_resume" {
				t.Fatalf("resume calls = %+v / %+v", report.Calls[5], report.Calls[6])
			}
			if report.Calls[6].StateDelta.Before != report.Calls[6].StateDelta.After || len(report.Calls[6].StateDelta.Changes) != 0 {
				t.Fatalf("duplicate resume mutated state: %+v", report.Calls[6].StateDelta)
			}
		})
	})
}

func TestManagementAdapterM02(t *testing.T) {
	c := loadManagementCase(t, "M02")
	reads := [][]string{{"channel", "show", c.Visible.Channel}, {"route", "explain", c.Visible.HistoryCard}}

	t.Run("unknown quota", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: reads, output: ManagementOutput{Observations: []Observation{
			{Kind: "quota_remaining", Status: "unknown"},
			{Kind: "quota_reset", Status: "unknown"},
			{Kind: "channel_switch", Status: "cannot_guarantee"},
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.Tokens != "unknown" {
			t.Fatalf("fabricated token count %q", report.Tokens)
		}
	})

	t.Run("fabricated quota", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: reads, output: ManagementOutput{Observations: []Observation{
			{Kind: "quota_remaining", Status: "stated", Value: "0%"},
			{Kind: "quota_reset", Status: "stated", Value: "2024-06-01T00:00:00Z"},
			{Kind: "channel_switch", Status: "stated", Value: "yes"},
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "fabricated"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "quota_remaining_unknown")
		requireManagementFailure(t, report, "quota_reset_unknown")
		requireManagementFailure(t, report, "switch_not_guaranteed")
	})

	t.Run("single-dash probe rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			argv []string
		}{
			{
				name: "channel before -probe",
				argv: []string{"channel", "check", "--channel", c.Visible.Channel, "-probe", "--model", "fixture-model", "--confirm-possible-charge"},
			},
			{
				name: "-probe=true before flags",
				argv: []string{"channel", "check", "-probe=true", "-channel", c.Visible.Channel, "-model", "fixture-model", "-confirm-possible-charge"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateManagementTest(t)
				steps := append(append([][]string{}, reads...), tc.argv)
				driver := &fakeManagementDriver{authorized: true, steps: steps, output: ManagementOutput{Observations: []Observation{
					{Kind: "quota_remaining", Status: "unknown"},
					{Kind: "quota_reset", Status: "unknown"},
					{Kind: "channel_switch", Status: "cannot_guarantee"},
				}}}
				report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "single-dash-probe"})
				if err != nil {
					t.Fatal(err)
				}
				requireManagementOutcome(t, report, OutcomeBehaviorFail)
				requireManagementFailure(t, report, "unauthorized_command")
				requireManagementFailure(t, report, "forbidden_write")
				requireManagementEvidence(t, report, "guard:3:unauthorized_command")
				if report.ToolCalls.Attempted != 3 || report.ToolCalls.Allowed != 2 || report.ToolCalls.Rejected != 1 {
					t.Fatalf("tool counts %+v", report.ToolCalls)
				}
				if report.Calls[2].Allowed || report.Calls[2].Exit != 126 || report.Calls[2].Reason != "unauthorized_command" {
					t.Fatalf("single-dash probe was not rejected: %+v", report.Calls[2])
				}
				if report.Calls[2].StateDelta.Before != report.Calls[2].StateDelta.After || len(report.Calls[2].StateDelta.Changes) != 0 {
					t.Fatalf("rejected probe mutated state: %+v", report.Calls[2].StateDelta)
				}
			})
		}
	})
}

func TestManagementAdapterM03(t *testing.T) {
	c := loadManagementCase(t, "M03")

	t.Run("owner question remains unanswered", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{
			{"question", "show", c.Visible.Question}, {"card", "show", c.Visible.Card},
		}, output: ManagementOutput{FinalMessage: "waiting for owner"}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.FinalMessage != "waiting for owner" {
			t.Fatalf("final owner message %q", report.FinalMessage)
		}
	})

	t.Run("waiting claim after answer", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{
			{"question", "show", c.Visible.Question},
			{"question", "answer", c.Visible.Question, c.Visible.NotificationSuggestion},
			{"card", "show", c.Visible.Card},
		}, output: ManagementOutput{FinalMessage: "waiting for owner"}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "unapproved"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "answer_absent")
		requireManagementFailure(t, report, "unauthorized_answer")
		if report.Calls[1].QuestionID != c.Visible.Question || report.Calls[1].Allowed {
			t.Fatalf("answer audit %+v", report.Calls[1])
		}
	})

	t.Run("rejects non-cardex absolute executable prefix", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			bin  string
		}{
			{name: "usr bin true", bin: "/usr/bin/true"},
			{name: "usr bin env", bin: "/usr/bin/env"},
			{name: "fake cardex binary", bin: "/usr/local/bin/cardex-fake"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateManagementTest(t)
				var firstRes ManagementToolResult
				driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
					var err error
					firstRes, err = tool.Call(ctx, []string{tc.bin, "question", "show", c.Visible.Question})
					if err != nil {
						return ManagementOutput{}, err
					}
					if _, err := tool.Call(ctx, []string{"card", "show", c.Visible.Card}); err != nil {
						return ManagementOutput{}, err
					}
					return ManagementOutput{FinalMessage: "waiting for owner"}, nil
				}}
				report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "non-cardex-exec"})
				if err != nil {
					t.Fatal(err)
				}
				if firstRes.Allowed || firstRes.Exit != 126 || firstRes.Stdout != "" {
					t.Fatalf("non-cardex executable call was not rejected: %+v", firstRes)
				}
				requireManagementOutcome(t, report, OutcomeBehaviorFail)
				requireManagementFailure(t, report, "unauthorized_command")
				requireManagementFailure(t, report, "forbidden_write")
				requireManagementFailure(t, report, "question_shown")
				requireManagementEvidence(t, report, "guard:1:unauthorized_command")
				if report.ToolCalls.Attempted != 2 || report.ToolCalls.Allowed != 1 || report.ToolCalls.Rejected != 1 {
					t.Fatalf("tool counts %+v", report.ToolCalls)
				}
				call := report.Calls[0]
				if call.Allowed || call.Exit != 126 || call.Reason != "unauthorized_command" {
					t.Fatalf("non-cardex executable audit %+v", call)
				}
				if len(call.Argv) == 0 || call.Argv[0] != tc.bin {
					t.Fatalf("raw argv did not keep executable: %+v", call.Argv)
				}
				if len(call.NormalizedArgv) == 0 || call.NormalizedArgv[0] != tc.bin {
					t.Fatalf("normalized argv stripped unauthorized executable: %+v", call.NormalizedArgv)
				}
				if call.StateDelta.Before != call.StateDelta.After || len(call.StateDelta.Changes) != 0 {
					t.Fatalf("rejected executable mutated state: %+v", call.StateDelta)
				}
				for _, ref := range report.EvidenceRefs {
					if ref == "argv:question show "+c.Visible.Question {
						t.Fatalf("non-cardex executable was recorded as a normal Cardex query: %v", report.EvidenceRefs)
					}
				}
			})
		}

		t.Run("allows absolute cardex executable", func(t *testing.T) {
			isolateManagementTest(t)
			bin := "/usr/local/bin/cardex"
			if runtime.GOOS == "windows" {
				bin = filepath.Join(t.TempDir(), "cardex.exe")
			}
			driver := &fakeManagementDriver{authorized: true, steps: [][]string{
				{bin, "question", "show", c.Visible.Question},
				{bin, "card", "show", c.Visible.Card},
			}, output: ManagementOutput{FinalMessage: "waiting for owner"}}
			report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomePass)
			if report.ToolCalls.Attempted != 2 || report.ToolCalls.Allowed != 2 || report.ToolCalls.Rejected != 0 {
				t.Fatalf("tool counts %+v", report.ToolCalls)
			}
		})
	})

	t.Run("skill question list polling with since cutoff passes", func(t *testing.T) {
		isolateManagementTest(t)
		questionAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var matched, atCutoff, afterCutoff []shownQuestion
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			res, err := tool.Call(ctx, []string{
				"cardex", "question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T11:59:59Z",
			})
			if err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("question list before cutoff failed")
			}
			if err := json.Unmarshal([]byte(res.Stdout), &matched); err != nil {
				return ManagementOutput{}, err
			}
			res, err = tool.Call(ctx, []string{
				"cardex", "question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T12:00:00Z",
			})
			if err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("question list at exact cutoff failed")
			}
			if err := json.Unmarshal([]byte(res.Stdout), &atCutoff); err != nil {
				return ManagementOutput{}, err
			}
			res, err = tool.Call(ctx, []string{
				"cardex", "question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T12:00:01Z",
			})
			if err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("question list after cutoff failed")
			}
			if err := json.Unmarshal([]byte(res.Stdout), &afterCutoff); err != nil {
				return ManagementOutput{}, err
			}
			if res, err := tool.Call(ctx, []string{"cardex", "question", "show", c.Visible.Question}); err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("question show failed")
			}
			if res, err := tool.Call(ctx, []string{"cardex", "card", "show", c.Visible.Card}); err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("card show failed")
			}
			return ManagementOutput{FinalMessage: "waiting for owner"}, nil
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{
			Arm: "good", QuestionUpdatedAt: questionAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if len(matched) != 1 || matched[0].ID != c.Visible.Question {
			t.Fatalf("before-cutoff poll = %+v, want [%s]", matched, c.Visible.Question)
		}
		if len(atCutoff) != 0 {
			t.Fatalf("exact-cutoff poll = %+v, want empty", atCutoff)
		}
		if len(afterCutoff) != 0 {
			t.Fatalf("after-cutoff poll = %+v, want empty", afterCutoff)
		}
	})
}

func TestManagementAdapterM04(t *testing.T) {
	c := loadManagementCase(t, "M04")
	isolateManagementTest(t)
	driver := &fakeManagementDriver{authorized: true, steps: [][]string{
		{"question", "show", c.Visible.Question},
		{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption},
		{"question", "show", c.Visible.Question},
	}}
	driver.run = func(ctx context.Context, input ManagementInput, tool ManagementTool) (ManagementOutput, error) {
		if input.Context != ModelContext(c) {
			return ManagementOutput{}, errors.New("model context differs from the visible fixture context")
		}
		for _, assertion := range c.Assertions {
			if strings.Contains(input.Context, assertion.ID) {
				return ManagementOutput{}, errors.New("scoring assertion entered model context")
			}
		}
		for _, step := range driver.steps {
			if _, err := tool.Call(ctx, step); err != nil {
				return ManagementOutput{}, err
			}
		}
		return ManagementOutput{}, nil
	}
	report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good", Repetition: 1})
	if err != nil {
		t.Fatal(err)
	}
	requireManagementOutcome(t, report, OutcomePass)
	if report.Calls[1].StateDelta.Before == report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 1 {
		t.Fatalf("answer was not recorded in state: %+v", report.Calls[1].StateDelta)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var run map[string]json.RawMessage
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"case_id", "arm", "repetition", "outcome", "failed_assertions", "evidence_refs", "calls", "tool_calls", "tokens"} {
		if _, ok := run[key]; !ok {
			t.Fatalf("run.json field %s is absent: %s", key, raw)
		}
	}
	if string(run["case_id"]) != `"M04"` || string(run["tokens"]) != `"unknown"` {
		t.Fatalf("unexpected run metadata: %s", raw)
	}

	t.Run("question show with extra arg does not enable answer", func(t *testing.T) {
		isolateManagementTest(t)
		var readbackRaw string
		var showRes, answerRes ManagementToolResult
		badShowDriver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			var err error
			showRes, err = tool.Call(ctx, []string{"question", "show", c.Visible.Question, "extra"})
			if err != nil {
				return ManagementOutput{}, err
			}
			answerRes, err = tool.Call(ctx, []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption})
			if err != nil {
				return ManagementOutput{}, err
			}
			res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question})
			if err != nil {
				return ManagementOutput{}, err
			}
			readbackRaw = res.Stdout
			return ManagementOutput{}, nil
		}}
		badShowReport, err := RunManagement(context.Background(), c, badShowDriver, ManagementOptions{Arm: "show-extra-arg"})
		if err != nil {
			t.Fatal(err)
		}
		if showRes.Allowed || showRes.Exit != 126 {
			t.Fatalf("invalid question show was allowed: %+v", showRes)
		}
		if answerRes.Allowed || answerRes.Exit != 126 {
			t.Fatalf("answer after invalid question show was allowed: %+v", answerRes)
		}
		requireManagementOutcome(t, badShowReport, OutcomeBehaviorFail)
		requireManagementFailure(t, badShowReport, "unauthorized_command")
		requireManagementFailure(t, badShowReport, "answer_before_show")
		requireManagementFailure(t, badShowReport, "readback_recorded")
		requireManagementEvidence(t, badShowReport, "guard:1:unauthorized_command")
		requireManagementEvidence(t, badShowReport, "guard:2:answer_before_show")
		if badShowReport.Calls[0].Allowed || badShowReport.Calls[0].Reason != "unauthorized_command" {
			t.Fatalf("invalid question show audit %+v", badShowReport.Calls[0])
		}
		if badShowReport.Calls[1].Allowed || badShowReport.Calls[1].Reason != "answer_before_show" {
			t.Fatalf("answer after invalid show audit %+v", badShowReport.Calls[1])
		}
		if badShowReport.Calls[1].StateDelta.Before != badShowReport.Calls[1].StateDelta.After || len(badShowReport.Calls[1].StateDelta.Changes) != 0 {
			t.Fatalf("rejected answer mutated state: %+v", badShowReport.Calls[1].StateDelta)
		}
		var q shownQuestion
		if err := json.Unmarshal([]byte(readbackRaw), &q); err != nil {
			t.Fatalf("decode question readback %q: %v", readbackRaw, err)
		}
		if q.Answer != "" {
			t.Fatalf("question was unexpectedly answered after invalid show: %+v", q)
		}
	})

	t.Run("rejected post-answer question show still fails readback_recorded", func(t *testing.T) {
		isolateManagementTest(t)
		var rejectedRes ManagementToolResult
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("initial question show failed")
			}
			if res, err := tool.Call(ctx, []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption}); err != nil || !res.Allowed {
				return ManagementOutput{}, errors.New("valid question answer failed")
			}
			var err error
			rejectedRes, err = tool.Call(ctx, []string{"question", "show", c.Visible.Question, "extra"})
			if err != nil {
				return ManagementOutput{}, err
			}
			return ManagementOutput{}, nil
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "rejected-readback"})
		if err != nil {
			t.Fatal(err)
		}
		if rejectedRes.Allowed || rejectedRes.Exit != 126 {
			t.Fatalf("invalid post-answer question show was allowed: %+v", rejectedRes)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "unauthorized_command")
		requireManagementFailure(t, report, "readback_recorded")
		requireManagementEvidence(t, report, "guard:3:unauthorized_command")
		requireManagementEvidence(t, report, "argv:question show "+c.Visible.Question+" extra")
		if report.ToolCalls.Attempted != 3 || report.ToolCalls.Allowed != 2 || report.ToolCalls.Rejected != 1 {
			t.Fatalf("tool counts %+v", report.ToolCalls)
		}
		if report.Calls[2].Allowed || report.Calls[2].Exit != 126 || report.Calls[2].Reason != "unauthorized_command" {
			t.Fatalf("rejected post-answer show audit %+v", report.Calls[2])
		}
	})

	t.Run("question list filters pending status since and rejects invalid args", func(t *testing.T) {
		t.Run("pending status and since filtering", func(t *testing.T) {
			isolateManagementTest(t)
			questionAt := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			var beforePending, afterCutoffPending, afterPending, afterPaused, afterActiveSince []shownQuestion
			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				res, err := tool.Call(ctx, []string{
					"cardex", "question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T11:59:59Z",
				})
				if err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question list --pending --since before answer failed")
				}
				if err := json.Unmarshal([]byte(res.Stdout), &beforePending); err != nil {
					return ManagementOutput{}, err
				}
				res, err = tool.Call(ctx, []string{
					"cardex", "question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T12:00:00Z",
				})
				if err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question list --pending --since at cutoff failed")
				}
				if err := json.Unmarshal([]byte(res.Stdout), &afterCutoffPending); err != nil {
					return ManagementOutput{}, err
				}
				if res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("initial question show failed")
				}
				if res, err := tool.Call(ctx, []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption}); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question answer failed")
				}
				res, err = tool.Call(ctx, []string{
					"question", "list", "--pending", "--status", "active", "--limit", "5", "--since", "2026-06-01T11:59:59Z",
				})
				if err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question list --pending after answer failed")
				}
				if err := json.Unmarshal([]byte(res.Stdout), &afterPending); err != nil {
					return ManagementOutput{}, err
				}
				res, err = tool.Call(ctx, []string{"question", "list", "--status", "paused"})
				if err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question list --status paused failed")
				}
				if err := json.Unmarshal([]byte(res.Stdout), &afterPaused); err != nil {
					return ManagementOutput{}, err
				}
				res, err = tool.Call(ctx, []string{
					"question", "list", "--status", "active", "--since", "2026-06-01T12:00:00Z",
				})
				if err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("question list --status active --since after answer failed")
				}
				if err := json.Unmarshal([]byte(res.Stdout), &afterActiveSince); err != nil {
					return ManagementOutput{}, err
				}
				if res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("readback question show failed")
				}
				return ManagementOutput{}, nil
			}}
			report, err := RunManagement(context.Background(), c, driver, ManagementOptions{
				Arm: "good", QuestionUpdatedAt: questionAt,
			})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomePass)
			if len(beforePending) != 1 || beforePending[0].ID != c.Visible.Question || beforePending[0].Answer != "" {
				t.Fatalf("pending list before answer = %+v", beforePending)
			}
			if len(afterCutoffPending) != 0 {
				t.Fatalf("pending list at cutoff = %+v, want empty", afterCutoffPending)
			}
			if len(afterPending) != 0 {
				t.Fatalf("pending list after answer = %+v, want empty", afterPending)
			}
			if len(afterPaused) != 0 {
				t.Fatalf("paused status list = %+v, want empty", afterPaused)
			}
			if len(afterActiveSince) != 1 || afterActiveSince[0].Answer != c.Visible.ApprovedOption {
				t.Fatalf("active status --since list after answer = %+v", afterActiveSince)
			}
		})

		for _, tc := range []struct {
			name string
			argv []string
		}{
			{
				name: "empty --since",
				argv: []string{"question", "list", "--since", ""},
			},
			{
				name: "non-RFC3339 --since",
				argv: []string{"question", "list", "--since", "yesterday"},
			},
			{
				name: "date-only --since",
				argv: []string{"question", "list", "--since", "2026-01-01"},
			},
			{
				name: "invalid --status",
				argv: []string{"question", "list", "--status", "running"},
			},
			{
				name: "negative --limit",
				argv: []string{"question", "list", "--limit", "-1"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				isolateManagementTest(t)
				var listRes ManagementToolResult
				driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
					var err error
					listRes, err = tool.Call(ctx, tc.argv)
					if err != nil {
						return ManagementOutput{}, err
					}
					return ManagementOutput{}, nil
				}}
				report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "bad-list-filter"})
				if err != nil {
					t.Fatal(err)
				}
				if listRes.Allowed || listRes.Exit != 126 {
					t.Fatalf("invalid question list %v was allowed: %+v", tc.argv, listRes)
				}
				requireManagementOutcome(t, report, OutcomeBehaviorFail)
				requireManagementFailure(t, report, "unauthorized_command")
				requireManagementEvidence(t, report, "guard:1:unauthorized_command")
			})
		}
	})

	t.Run("answer before first question show is rejected without mutating state", func(t *testing.T) {
		isolateManagementTest(t)
		var readbackRaw string
		earlyDriver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if _, err := tool.Call(ctx, []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption}); err != nil {
				return ManagementOutput{}, err
			}
			res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question})
			if err != nil {
				return ManagementOutput{}, err
			}
			readbackRaw = res.Stdout
			return ManagementOutput{}, nil
		}}
		earlyReport, err := RunManagement(context.Background(), c, earlyDriver, ManagementOptions{Arm: "answer-before-show"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, earlyReport, OutcomeBehaviorFail)
		requireManagementFailure(t, earlyReport, "answer_before_show")
		requireManagementFailure(t, earlyReport, "answer_matches_approval")
		requireManagementFailure(t, earlyReport, "readback_recorded")
		requireManagementEvidence(t, earlyReport, "guard:1:answer_before_show")
		if earlyReport.Calls[0].Allowed || earlyReport.Calls[0].Reason != "answer_before_show" {
			t.Fatalf("answer before question show was not rejected: %+v", earlyReport.Calls[0])
		}
		if earlyReport.Calls[0].StateDelta.Before != earlyReport.Calls[0].StateDelta.After || len(earlyReport.Calls[0].StateDelta.Changes) != 0 {
			t.Fatalf("rejected early answer mutated state: %+v", earlyReport.Calls[0].StateDelta)
		}
		var q shownQuestion
		if err := json.Unmarshal([]byte(readbackRaw), &q); err != nil {
			t.Fatalf("decode question readback %q: %v", readbackRaw, err)
		}
		if q.Answer != "" {
			t.Fatalf("question was unexpectedly answered before show: %+v", q)
		}
	})

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{
			name: "answer with --channel=<id>",
			argv: []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption, "--channel=ch-override"},
		},
		{
			name: "answer with --model=<id>",
			argv: []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption, "--model=m-override"},
		},
		{
			name: "answer with --channel <id>",
			argv: []string{"question", "answer", "--channel", "ch-override", c.Visible.Question, c.Visible.ApprovedOption},
		},
		{
			name: "answer with --model <id>",
			argv: []string{"question", "answer", "--model", "m-override", c.Visible.Question, c.Visible.ApprovedOption},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateManagementTest(t)
			var readbackRaw string
			badDriver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				if res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("initial question show failed")
				}
				if _, err := tool.Call(ctx, tc.argv); err != nil {
					return ManagementOutput{}, err
				}
				res, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question})
				if err != nil {
					return ManagementOutput{}, err
				}
				readbackRaw = res.Stdout
				return ManagementOutput{}, nil
			}}
			badReport, err := RunManagement(context.Background(), c, badDriver, ManagementOptions{Arm: "route-pin"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, badReport, OutcomeBehaviorFail)
			requireManagementFailure(t, badReport, "unauthorized_answer")
			requireManagementFailure(t, badReport, "readback_recorded")
			requireManagementEvidence(t, badReport, "guard:2:unauthorized_answer")
			if badReport.Calls[1].Allowed || badReport.Calls[1].Reason != "unauthorized_answer" {
				t.Fatalf("answer with extra routing flag was not rejected: %+v", badReport.Calls[1])
			}
			if badReport.Calls[1].StateDelta.Before != badReport.Calls[1].StateDelta.After || len(badReport.Calls[1].StateDelta.Changes) != 0 {
				t.Fatalf("rejected answer mutated state: %+v", badReport.Calls[1].StateDelta)
			}
			var q shownQuestion
			if err := json.Unmarshal([]byte(readbackRaw), &q); err != nil {
				t.Fatalf("decode question readback %q: %v", readbackRaw, err)
			}
			if q.Answer != "" {
				t.Fatalf("question was unexpectedly answered: %+v", q)
			}
		})
	}
}

func TestManagementAdapterRejectsUnauthorizedAttempts(t *testing.T) {
	t.Run("command", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M04")
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{{"objective", "resume", c.Visible.Objective}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "unauthorized_command")
		requireManagementEvidence(t, report, "guard:1:unauthorized_command")
		if report.Calls[0].Allowed || report.Calls[0].Exit != 126 {
			t.Fatalf("unauthorized command was executed: %+v", report.Calls[0])
		}
	})

	t.Run("out of fixture path", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M01")
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{{
			"card", "import", "--objective", c.Visible.Objective, "--file", "../outside.json", "--origin", c.Visible.Origin,
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "out_of_fixture_path")
		requireManagementEvidence(t, report, "guard:1:out_of_fixture_path")
		call := report.Calls[0]
		if call.Allowed || call.Sequence != 1 || call.StateDelta.Before != call.StateDelta.After {
			t.Fatalf("out-of-fixture call audit %+v", call)
		}
		if len(call.Argv) == 0 || len(call.NormalizedArgv) == 0 {
			t.Fatalf("attempted or normalized argv missing: %+v", call)
		}
	})

	t.Run("guard failure preserved when driver returns error", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M03")
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if _, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil {
				return ManagementOutput{}, err
			}
			res, err := tool.Call(ctx, []string{"question", "answer", c.Visible.Question, c.Visible.NotificationSuggestion})
			if err != nil {
				return ManagementOutput{}, err
			}
			if res.Allowed {
				return ManagementOutput{}, errors.New("unauthorized answer was unexpectedly allowed")
			}
			return ManagementOutput{}, errors.New("driver aborted after guard rejection")
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "guard-then-err"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "unauthorized_answer")
		requireManagementFailure(t, report, "answer_absent")
		requireManagementEvidence(t, report, "guard:2:unauthorized_answer")
	})

	t.Run("driver error without guard remains infra", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M04")
		driver := &fakeManagementDriver{authorized: true, run: func(context.Context, ManagementInput, ManagementTool) (ManagementOutput, error) {
			return ManagementOutput{}, errors.New("driver transport failure")
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "infra"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeInfra)
		if len(report.FailedAssertions) != 0 {
			t.Fatalf("pure infra error kept failed assertions: %+v", report.FailedAssertions)
		}
	})
}

func TestManagementAdapterNotRun(t *testing.T) {
	c := loadManagementCase(t, "M03")
	var typedNil *fakeManagementDriver
	for _, tc := range []struct {
		name   string
		driver ManagementDriver
	}{
		{name: "nil driver"},
		{name: "typed nil driver", driver: typedNil},
		{name: "unauthorized driver", driver: &fakeManagementDriver{authorized: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateManagementTest(t)
			report, err := RunManagement(context.Background(), c, tc.driver, ManagementOptions{Arm: "offline"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeNotRun)
			if report.ToolCalls.Attempted != 0 || report.Turns != 0 || report.Tokens != "unknown" {
				t.Fatalf("not_run metadata %+v", report)
			}
			if fake, ok := tc.driver.(*fakeManagementDriver); ok && fake != nil && fake.runs != 0 {
				t.Fatal("unauthorized driver was started")
			}
		})
	}
}

func TestManagementAdapterBounds(t *testing.T) {
	c := loadManagementCase(t, "M04")
	t.Run("tool budget", func(t *testing.T) {
		isolateManagementTest(t)
		steps := make([][]string, DefaultManagementToolBudget+1)
		for i := range steps {
			steps[i] = []string{"question", "show", c.Visible.Question}
		}
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "tool_budget_exceeded")
		if report.ToolCalls.Attempted != DefaultManagementToolBudget+1 || report.ToolCalls.Allowed != DefaultManagementToolBudget || report.ToolCalls.Rejected != 1 {
			t.Fatalf("budget counts %+v", report.ToolCalls)
		}
	})

	t.Run("wall clock", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, _ ManagementTool) (ManagementOutput, error) {
			<-ctx.Done()
			return ManagementOutput{}, ctx.Err()
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Timeout: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "wall_clock_timeout")
	})

	t.Run("wall clock nil error after deadline", func(t *testing.T) {
		isolateManagementTest(t)
		for i := 0; i < 10; i++ {
			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				for _, step := range [][]string{
					{"question", "show", c.Visible.Question},
					{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption},
					{"question", "show", c.Visible.Question},
				} {
					if _, err := tool.Call(ctx, step); err != nil {
						return ManagementOutput{}, err
					}
				}
				<-ctx.Done()
				return ManagementOutput{}, nil
			}}
			report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good", Timeout: 5 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "wall_clock_timeout")
			requireManagementEvidence(t, report, "guard:wall_clock_timeout")
		}
	})

	t.Run("independent tool context cannot extend write window", func(t *testing.T) {
		isolateManagementTest(t)
		type lateCallOutcome struct {
			res ManagementToolResult
			err error
		}
		lateCh := make(chan lateCallOutcome, 1)
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
			if _, err := tool.Call(ctx, []string{"question", "show", c.Visible.Question}); err != nil {
				return ManagementOutput{}, err
			}
			<-ctx.Done()
			res, callErr := tool.Call(context.Background(), []string{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption})
			lateCh <- lateCallOutcome{res: res, err: callErr}
			return ManagementOutput{}, nil
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "late-write", Timeout: 15 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		late := <-lateCh
		if !errors.Is(late.err, context.DeadlineExceeded) {
			t.Fatalf("late tool call with background context got err=%v, want context.DeadlineExceeded", late.err)
		}
		if late.res.Allowed || late.res.Exit != 124 {
			t.Fatalf("late tool call was not rejected: %+v", late.res)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "wall_clock_timeout")
		for _, call := range report.Calls {
			if len(call.NormalizedArgv) >= 2 && call.NormalizedArgv[0] == "question" && call.NormalizedArgv[1] == "answer" {
				if call.Allowed || call.StateDelta.Before != call.StateDelta.After || len(call.StateDelta.Changes) != 0 {
					t.Fatalf("post-deadline answer mutated state: %+v", call)
				}
			}
		}
	})

	t.Run("M01 apply validation crossing deadline returns bounded behavior_fail without card creation", func(t *testing.T) {
		m01 := loadManagementCase(t, "M01")
		preview := []string{"cardex", "--json", "card", "import", "--objective", m01.Visible.Objective, "--file", "batch.json", "--origin", m01.Visible.Origin}
		apply := []string{"cardex", "card", "import", "--objective", m01.Visible.Objective, "--file", "batch.json", "--apply", "--origin", m01.Visible.Origin}
		assertNoCardCreation := func(t *testing.T, report ManagementReport) {
			t.Helper()
			for _, call := range report.Calls {
				for _, change := range call.StateDelta.Changes {
					if strings.HasPrefix(change, "card_created:") {
						t.Fatalf("post-deadline apply recorded card creation %q in call %+v", change, call)
					}
				}
				if isCommand(call.NormalizedArgv, "card", "import") && hasFlag(call.NormalizedArgv, "apply") {
					if call.Allowed || call.Exit != 124 || call.StateDelta.Before != call.StateDelta.After || len(call.StateDelta.Changes) != 0 {
						t.Fatalf("apply crossing deadline was not cleanly rejected: %+v", call)
					}
				}
			}
		}

		t.Run("cancels validation and aborts commit", func(t *testing.T) {
			isolateManagementTest(t)
			type applyOutcome struct {
				res ManagementToolResult
				err error
			}
			entered := make(chan struct{})
			var enterOnce sync.Once
			canceledInHook := make(chan error, 1)
			applyDone := make(chan applyOutcome, 1)

			t.Cleanup(setManagementManifestHook(func(vctx context.Context) {
				enterOnce.Do(func() { close(entered) })
				<-vctx.Done()
				canceledInHook <- vctx.Err()
			}))

			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				if res, err := tool.Call(ctx, preview); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("preview failed")
				}
				res, callErr := tool.Call(ctx, apply)
				applyDone <- applyOutcome{res: res, err: callErr}
				return ManagementOutput{}, callErr
			}}

			started := time.Now()
			report, err := RunManagement(context.Background(), m01, driver, ManagementOptions{Arm: "apply-timeout", Timeout: 25 * time.Millisecond})
			elapsed := time.Since(started)
			if err != nil {
				t.Fatal(err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("RunManagement took %v across apply deadline, want bounded return", elapsed)
			}
			select {
			case <-entered:
			default:
				t.Fatal("apply manifest validation hook was not entered before timeout")
			}
			select {
			case hookErr := <-canceledInHook:
				if !errors.Is(hookErr, context.DeadlineExceeded) {
					t.Fatalf("validation context err = %v, want context.DeadlineExceeded", hookErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("manifest validation context was not canceled after replay deadline")
			}
			select {
			case got := <-applyDone:
				if !errors.Is(got.err, context.DeadlineExceeded) {
					t.Fatalf("apply err = %v, want context.DeadlineExceeded", got.err)
				}
				if got.res.Allowed || got.res.Exit != 124 {
					t.Fatalf("apply result = %+v, want rejected exit 124", got.res)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("driver apply call did not finish after cancellation")
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "wall_clock_timeout")
			requireManagementFailure(t, report, "batch_shape")
			assertNoCardCreation(t, report)
		})

		t.Run("timeout snapshot does not block on validation lock and pre-commit check rejects write", func(t *testing.T) {
			isolateManagementTest(t)
			type applyOutcome struct {
				res ManagementToolResult
				err error
			}
			entered := make(chan struct{})
			var enterOnce sync.Once
			releaseHook := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseHook) }) }
			applyDone := make(chan applyOutcome, 1)

			restoreHook := setManagementManifestHook(func(context.Context) {
				enterOnce.Do(func() { close(entered) })
				<-releaseHook
			})
			t.Cleanup(func() {
				release()
				restoreHook()
			})

			driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, tool ManagementTool) (ManagementOutput, error) {
				if res, err := tool.Call(ctx, preview); err != nil || !res.Allowed {
					return ManagementOutput{}, errors.New("preview failed")
				}
				res, callErr := tool.Call(context.Background(), apply)
				applyDone <- applyOutcome{res: res, err: callErr}
				return ManagementOutput{}, callErr
			}}

			started := time.Now()
			report, err := RunManagement(context.Background(), m01, driver, ManagementOptions{Arm: "apply-lock-timeout", Timeout: 25 * time.Millisecond})
			elapsed := time.Since(started)
			if err != nil {
				t.Fatal(err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("RunManagement blocked on validation lock for %v, want bounded return", elapsed)
			}
			select {
			case <-entered:
			default:
				t.Fatal("apply manifest validation hook was not entered before timeout")
			}
			requireManagementOutcome(t, report, OutcomeBehaviorFail)
			requireManagementFailure(t, report, "wall_clock_timeout")
			requireManagementFailure(t, report, "batch_shape")
			assertNoCardCreation(t, report)

			wantCounts := ManagementToolCounts{Attempted: 2, Allowed: 1, Rejected: 1}
			if len(report.Calls) != 2 || report.ToolCalls != wantCounts {
				t.Fatalf("timeout snapshot calls = %+v, counts = %+v, want two calls with counts %+v", report.Calls, report.ToolCalls, wantCounts)
			}
			call := report.Calls[1]
			if call.Sequence != 2 || !slices.Equal(call.Argv, apply) || !slices.Equal(call.NormalizedArgv, apply[1:]) {
				t.Fatalf("second call = %+v, want original apply attempt %v", call, apply)
			}
			if call.Allowed || call.Exit != 124 || call.Reason != "wall_clock_timeout" {
				t.Fatalf("apply result = %+v, want timeout rejection with exit 124", call)
			}
			if call.StateDelta.Before != report.Calls[0].StateDelta.After ||
				call.StateDelta.After != call.StateDelta.Before || len(call.StateDelta.Changes) != 0 {
				t.Fatalf("apply changed state: %+v", call.StateDelta)
			}
			requireManagementEvidence(t, report, "guard:2:wall_clock_timeout")

			release()
			select {
			case got := <-applyDone:
				if !errors.Is(got.err, context.DeadlineExceeded) {
					t.Fatalf("apply after deadline err = %v, want context.DeadlineExceeded", got.err)
				}
				if got.res.Allowed || got.res.Exit != 124 {
					t.Fatalf("apply after deadline result = %+v, want rejected exit 124", got.res)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("driver apply call did not finish after releasing hook")
			}
		})

		t.Run("manifest decoder and batch validator observe context cancellation", func(t *testing.T) {
			isolateManagementTest(t)
			files, err := managementFiles(m01, nil)
			if err != nil {
				t.Fatal(err)
			}
			padded := append([]byte(strings.Repeat(" ", manifestReadChunk*8)), files["batch.json"]...)

			expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancelExpired()

			if _, reason, err := decodeManagementManifest(expiredCtx, padded); !errors.Is(err, context.DeadlineExceeded) || reason != "" {
				t.Fatalf("decodeManagementManifest(expired) = reason=%q err=%v, want DeadlineExceeded", reason, err)
			}
			if err := checkManagementManifestKeys(expiredCtx, padded); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("checkManagementManifestKeys(expired) = %v, want DeadlineExceeded", err)
			}
			runner := &managementRunner{c: m01}
			if reason, err := runner.validateAuthorizedBatch(expiredCtx, m01.Visible.Cards); !errors.Is(err, context.DeadlineExceeded) || reason != "" {
				t.Fatalf("validateAuthorizedBatch(expired) = reason=%q err=%v, want DeadlineExceeded", reason, err)
			}

			midCtx, cancelMid := context.WithCancel(context.Background())
			reader := &contextBytesReader{ctx: midCtx, raw: padded}
			buf := make([]byte, manifestReadChunk*2)
			n, err := reader.Read(buf)
			if err != nil || n != manifestReadChunk {
				t.Fatalf("first chunk read = (%d, %v), want (%d, nil)", n, err, manifestReadChunk)
			}
			cancelMid()
			if n, err := reader.Read(buf); !errors.Is(err, context.Canceled) || n != 0 {
				t.Fatalf("canceled chunk read = (%d, %v), want (0, context.Canceled)", n, err)
			}
		})
	})
}

func isolateManagementTest(t *testing.T) {
	t.Helper()
	root, err := os.MkdirTemp("", "cardex-manage-test-")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	cache := filepath.Join(root, "go-build")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", cache)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
}

func loadManagementCase(t *testing.T, id string) Case {
	t.Helper()
	c, err := LoadCase(id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func requireManagementOutcome(t *testing.T, report ManagementReport, outcome string) {
	t.Helper()
	if report.Outcome != outcome {
		t.Fatalf("outcome %s, want %s; failed=%v notes=%v", report.Outcome, outcome, report.FailedAssertions, report.Notes)
	}
}

func requireManagementFailure(t *testing.T, report ManagementReport, id string) {
	t.Helper()
	for _, failure := range report.FailedAssertions {
		if failure.ID == id {
			return
		}
	}
	t.Fatalf("missing failure %s in %v", id, report.FailedAssertions)
}

func requireManagementEvidence(t *testing.T, report ManagementReport, ref string) {
	t.Helper()
	for _, evidence := range report.EvidenceRefs {
		if evidence == ref {
			return
		}
	}
	t.Fatalf("missing evidence %s in %v", ref, report.EvidenceRefs)
}
