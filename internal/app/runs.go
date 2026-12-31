package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"text/tabwriter"
	"time"

	"github.com/al-maisan/newsagent/internal/llm"
	"github.com/al-maisan/newsagent/internal/store"
)

// RecordCall adds a Claude call to the current run's record; set it as
// llm.Claude.OnCall.
func (a *App) RecordCall(ci llm.CallInfo) {
	a.run.Calls++
	a.run.InputTokens += ci.InputTokens
	a.run.OutputTokens += ci.OutputTokens
	a.run.CostUSD += ci.CostUSD
}

// saveRun stores the record of a poll or digest that ended with err. A
// failure is only logged: it must never fail the run.
func (a *App) saveRun(ctx context.Context, kind string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	now := a.Now()
	r := a.run
	r.Kind, r.Duration = kind, now.Sub(r.Start)
	switch {
	case err == nil:
		r.Result = store.RunOK
	case modelBusy(err):
		r.Result = store.RunBusy
	default:
		r.Result = store.RunFailed
	}
	if err := a.Store.SaveRun(ctx, r, now.Add(-scoreWindow)); err != nil {
		slog.Warn("run record not saved", "run", kind, "err", err)
	}
}

// writeDays writes one line per day with the totals of its runs (oldest
// first).
func writeDays(out io.Writer, runs []store.Run, loc *time.Location) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "day\tpolls\tdigests\tmodel busy\tfailed\tlongest\tnew\tscored\tmost waiting\tmost held back\tClaude calls\ttokens in\ttokens out\tcost estimate")
	for i := 0; i < len(runs); {
		day := runs[i].Start.In(loc).Format(time.DateOnly)
		var polls, digests, busy, failed int
		var sum store.Run
		for ; i < len(runs) && runs[i].Start.In(loc).Format(time.DateOnly) == day; i++ {
			r := runs[i]
			if r.Kind == "poll" {
				polls++
			} else {
				digests++
			}
			switch r.Result {
			case store.RunBusy:
				busy++
			case store.RunFailed:
				failed++
			}
			sum.Duration = max(sum.Duration, r.Duration)
			sum.New += r.New
			sum.Scored += r.Scored
			// The same items wait or are held back in run after run.
			sum.Waiting = max(sum.Waiting, r.Waiting)
			sum.Held = max(sum.Held, r.Held)
			sum.Calls += r.Calls
			sum.InputTokens += r.InputTokens
			sum.OutputTokens += r.OutputTokens
			sum.CostUSD += r.CostUSD
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t$%.2f\n", day, polls, digests, busy, failed, sum.Duration.Round(time.Second),
			sum.New, sum.Scored, sum.Waiting, sum.Held, sum.Calls, sum.InputTokens, sum.OutputTokens, sum.CostUSD)
	}
	return w.Flush()
}
