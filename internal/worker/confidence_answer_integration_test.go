//go:build integration

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/home-operations/kritika/internal/adapter"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/metrics"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/tuning"
)

// scorerCall is what one call of the scorer looked like to its provider.
type scorerCall struct {
	// slots are the keys of the model slots that the account held.
	slots []string
	// cap is the output cap, asked when the call came, and deadline when it
	// must end.
	cap             int64
	asked, deadline time.Time
}

// TestUnusableConfidenceAnswerAskedAgain: a scorer's answer that is cut off
// or has the wrong form is asked for once more, of the fallback where one is
// set and of the same model otherwise. Each call holds a slot of its own
// model alone, both share the score's time, each is recorded and charged,
// and a review whose second answer is no better is left unscored.
func TestUnusableConfidenceAnswerAskedAgain(t *testing.T) {
	h := newAgenticHarness(t, 1773)
	answer := func(stop model.StopReason, output int64, cost float64, input string) model.StepResponse {
		r := model.StepResponse{Stop: stop, Usage: model.Usage{Input: 100, Output: output}, CostUSD: cost}
		if input != "" {
			r.ToolCalls = []model.ToolCall{{ID: "call", Name: "confidence", Input: json.RawMessage(input)}}
		}
		return r
	}
	scored := answer(model.StopToolUse, 7, 0.25, `{"risk":"low","concern":false,"reject":false,"bumps":[],"reason":"Nothing stands out."}`)
	misshapen := answer(model.StopToolUse, 9, 0.5, `{"risk":"low","concern":false,"reject":false,"bumps":"none","reason":"Nothing stands out."}`)
	cutOff := answer(model.StopMaxTokens, 8192, 1.5, "")
	cutShort := answer(model.StopMaxTokens, 8192, 1.5, `{"risk":"low","conc`)
	costly := cutOff
	costly.Usage.Input = 1_000_000

	var mu sync.Mutex
	var answers []model.StepResponse
	var seen []scorerCall
	h.setSteppers(&adapter.Steppers{Build: func(configfile.Provider) (model.Stepper, error) {
		return model.StepperFunc(func(ctx context.Context, req model.StepRequest) (model.StepResponse, error) {
			c := scorerCall{cap: req.MaxTokens, asked: time.Now()}
			c.deadline, _ = ctx.Deadline()
			if err := h.st.WithAccount(ctx, h.account.ID(), func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT array_agg(model_key) FROM model_leases
					WHERE account_id = $1 AND job_id IS NOT NULL AND expires_at >= now()`, h.account.ID()).Scan(&c.slots)
			}); err != nil {
				return model.StepResponse{}, err
			}
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, c)
			if len(answers) == 0 {
				return model.StepResponse{}, fmt.Errorf("%s was asked once too often", req.Model)
			}
			resp := answers[0]
			answers = answers[1:]
			resp.Model = req.Model
			return resp, nil
		}), nil
	}})
	reg := prometheus.NewRegistry()
	h.setMetrics(metrics.New(reg))
	t.Cleanup(func() { h.review.Current.Set(h.file) })

	const judge, backup, small configfile.ModelRef = "gateway/judge", "opencode/backup", "gateway/small"
	tests := []struct {
		name     string
		fallback configfile.ModelRef
		limit    int64
		answers  []model.StepResponse
		// calls are the models asked, in order, and scored whether the last
		// one's answer is the review's score.
		calls  []configfile.ModelRef
		scored bool
		// counted is the confidence calls the metrics gain, by model, route
		// and outcome.
		counted map[string]int
	}{
		{name: "a usable answer is not asked for again", answers: []model.StepResponse{scored}, calls: []configfile.ModelRef{judge}, scored: true,
			counted: map[string]int{"gateway/judge primary ok": 1}},
		{name: "an answer cut off before the call", answers: []model.StepResponse{cutOff, scored},
			calls: []configfile.ModelRef{judge, judge}, scored: true,
			counted: map[string]int{"gateway/judge primary error": 1, "gateway/judge primary ok": 1}},
		{name: "an answer cut off within the call goes to the fallback", fallback: backup, answers: []model.StepResponse{cutShort, scored},
			calls: []configfile.ModelRef{judge, backup}, scored: true,
			counted: map[string]int{"gateway/judge primary error": 1, "opencode/backup fallback ok": 1}},
		{name: "a fallback on the same provider", fallback: small, answers: []model.StepResponse{cutOff, scored},
			calls: []configfile.ModelRef{judge, small}, scored: true,
			counted: map[string]int{"gateway/judge primary error": 1, "gateway/small fallback ok": 1}},
		{name: "an answer of the wrong form", answers: []model.StepResponse{misshapen, scored}, calls: []configfile.ModelRef{judge, judge}, scored: true,
			counted: map[string]int{"gateway/judge primary error": 1, "gateway/judge primary ok": 1}},
		{name: "two answers cut off leave the review unscored", fallback: backup, answers: []model.StepResponse{cutOff, cutShort},
			calls:   []configfile.ModelRef{judge, backup},
			counted: map[string]int{"gateway/judge primary error": 1, "opencode/backup fallback error": 1}},
		// The last, since it spends the account's month.
		{name: "a first answer that spends the month's cap is the only one", limit: 500_000, answers: []model.StepResponse{costly, scored},
			calls: []configfile.ModelRef{judge}, counted: map[string]int{"gateway/judge primary error": 1}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := *h.file
			file.Defaults.Confidence.Model = new(judge)
			file.Defaults.Confidence.Fallback = &tt.fallback
			file.Defaults.Limits.TokensPerMonth = &tt.limit
			h.review.Current.Set(&file)
			before := confidenceCalls(t, reg)
			mu.Lock()
			answers, seen = tt.answers, nil
			mu.Unlock()

			head := h.commit(t, "main.go", fmt.Sprintf("package main\n\nfunc b%d() {}\n", i))
			h.sm.reset(scriptSubmit)
			h.dispatch(t, head)
			id, status, errText := h.waitReview(t, head)
			if status != "completed" {
				t.Fatalf("status = %s (%s)", status, errText)
			}
			var wantScored string
			var wantCalls, wantCharged []string
			for i, ref := range tt.calls {
				a := tt.answers[i]
				wantCalls = append(wantCalls, ref.Model())
				wantCharged = append(wantCharged, fmt.Sprintf("%s %d %d %.6f", ref.Model(), a.Usage.Input, a.Usage.Output, a.CostUSD))
				if tt.scored {
					wantScored = ref.Model()
				}
			}
			var scoredBy string
			var calls, charged []string
			if err := h.st.WithAccount(h.ctx, h.account.ID(), func(tx pgx.Tx) error {
				return tx.QueryRow(h.ctx, `SELECT coalesce(v.confidence->>'model', ''),
						(SELECT array_agg(m.model ORDER BY m.created_at) FROM model_calls m WHERE m.review_id = v.id AND m.kind = 'confidence'),
						(SELECT array_agg(concat_ws(' ', u.model, u.input_tokens, u.output_tokens, u.cost_usd) ORDER BY u.created_at)
							FROM usage u WHERE u.review_id = v.id AND u.role = 'confidence')
					FROM reviews v WHERE v.id = $1`, id).Scan(&scoredBy, &calls, &charged)
			}); err != nil {
				t.Fatal(err)
			}
			if scoredBy != wantScored || !slices.Equal(calls, wantCalls) || !slices.Equal(charged, wantCharged) {
				t.Errorf("scored by %q with calls to %q, charged %q; want %q with %q, charged %q", scoredBy, calls, charged, wantScored, wantCalls, wantCharged)
			}
			got := confidenceCalls(t, reg)
			for k, n := range before {
				if got[k] -= n; got[k] == 0 {
					delete(got, k)
				}
			}
			if !maps.Equal(got, tt.counted) {
				t.Errorf("calls counted = %v, want %v", got, tt.counted)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != len(tt.calls) {
				t.Fatalf("%d calls reached a provider, want %d", len(seen), len(tt.calls))
			}
			w := tuning.Get().Worker
			for i, c := range seen {
				if !slices.Equal(c.slots, []string{string(tt.calls[i])}) || c.cap != w.ConfidenceMaxOutputTokens {
					t.Errorf("call %d held the slots %q with a cap of %d, want one of %s with %d", i, c.slots, c.cap, tt.calls[i], w.ConfidenceMaxOutputTokens)
				}
				// The score's time began before its first call.
				if end := seen[0].asked.Add(w.ConfidenceTimeout); c.deadline.IsZero() || c.deadline.After(end) {
					t.Errorf("call %d can run until %s, past the score's own end, %s at the latest", i, c.deadline, end)
				}
			}
		})
	}
}

// confidenceCalls is kritika_model_calls_total of the scorer's calls, by
// model, route and outcome.
func confidenceCalls(t *testing.T, reg *prometheus.Registry) map[string]int {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, f := range families {
		if f.GetName() != "kritika_model_calls_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["role"] == "confidence" {
				out[strings.Join([]string{labels["model"], labels["route"], labels["outcome"]}, " ")] += int(m.GetCounter().GetValue())
			}
		}
	}
	return out
}
