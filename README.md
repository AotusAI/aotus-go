# Aotus Go SDK

```bash
go get github.com/AotusAI/aotus-go@latest
```

Run the Aotus agent from Go. Standard library only; Go 1.22+.

`Query` and `Open` drive the `aotus` CLI installed **on this machine**, so your
settings, permission rules, hooks and MCP servers apply, and every tool call
the agent wants to make can be approved or refused from your code. They need
`aotus` 1.0.0 or newer:

```bash
npm i -g @aotus/cli@latest
aotus auth login            # or set AOTUS_API_KEY
```

## One prompt

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/AotusAI/aotus-go"
)

func main() {
	ctx := context.Background()
	events, sess, err := aotus.Query(ctx, "fix the failing test", aotus.CLIOptions{
		AllowedTools: []string{"read_file", "run_command(npm test:*)"},
		MaxCostUSD:   1,
		CanUseTool: func(ctx context.Context, tool string, input map[string]any, pc aotus.PermissionContext) aotus.PermissionResult {
			if tool == "edit_file" {
				return aotus.Allow()
			}
			return aotus.Deny("read-only please")
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	for ev := range events {
		if ev.Type == "result" {
			fmt.Println(ev.Result.Result, ev.Result.CostUSD)
		}
	}
	if err := sess.Wait(); err != nil {
		log.Fatal(err) // *ProcessError or *SchemaError
	}
	fmt.Println("exit code:", sess.ExitCode())
}
```

## Several turns

`Open(ctx, opts)` starts an idle session. Call `sess.Send(text)` for each
turn and read `events` up to that turn's `result`.

- `sess.Interrupt()` stops the current turn only.
- `sess.End()` closes the session once pending turns finish.
- `sess.Close()`, or cancelling `ctx`, kills it.

## Permissions

With `CanUseTool` set, every tool call that your settings don't already allow
or deny is sent to your function, which returns `Allow()`, `Deny(reason)`, or
`AllowWith(input)` to allow with rewritten input. A panicking callback denies. Without a
callback, those calls are denied and the result says how to allow them.

## Errors and exit codes

`sess.Wait()` returns:

- `*ProcessError`: `aotus` could not start, or exited without a result.
  `errors.Is(err, aotus.ErrCLITooOld)` means the installed `aotus`
  predates this protocol; upgrade it as above.
- `*SchemaError`: `aotus` speaks a newer event schema than this SDK. Upgrade
  the SDK.

A run that finishes but fails is not an error from `Wait`. Check
`sess.ExitCode()`:

| Code | Meaning |
|---|---|
| `0` | success |
| `1` | runtime error (model, tool or network failure after retries) |
| `2` | usage error (bad flags or options) |
| `3` | authentication error (not logged in) |
| `4` | quota or plan limit reached |
| `5` | `MaxCostUSD` / `MaxTokens` guard tripped |
| `6` | permission denied (every mutating tool call was refused) |
| `124` | `TimeoutMs` reached |
| `130` | interrupted |

`MaxCostUSD` is checked after each model response, so a run can go over by
at most one response. For a model the CLI has no price for, the cost can only
be enforced if the endpoint reports it; set `MaxTokens` as well.

`aotus.RequireSuccess(result)` turns an error result into an error:
a `*PlanRequiredError` for a plan-gated one (below), a `*ProcessError`
otherwise, and `nil` on success.

## Using Auto mode

Auto mode lets Aotus pick the model for each step: Capuchin by default,
a frontier model only when the task needs it. Set `Model: "auto-mode"` (or
`"aotus-auto"`), or `"auto-max"` for Max quality. The plain `"auto"`
still means your default model, not Auto mode. Auto needs a Pro plan or
above (Max: Pro+); on other plans the result has exit code 4 and
`Result.PlanRequired` set.

```go
err := aotus.RequireSuccess(result)
var pr *aotus.PlanRequiredError
if errors.As(err, &pr) {
	fmt.Println(pr.Error(), pr.UpgradeURL())
	if pr.Plan.FallbackModel != "" { // e.g. capuchin-reason
		// run again with Model: pr.Plan.FallbackModel
	}
}
```

`*PlanRequiredError` unwraps to a `*ProcessError`, so existing `errors.As`
checks still match. Each `system/route` event has `ev.Route` set (requested,
routed, reason, escalations used); it is informational, and the routed model
can change from step to step.

## Finding `aotus`

`PathToAotus`, then `$AOTUS_PATH`, then `aotus` on `PATH`. The events are the ones
`aotus -p -o stream-json` prints, at `schema_version` 1
(`aotus.SupportedSchemaVersion`).

## Billing and usage

`client.Billing` and `client.Usage` read and change the plan, credits and
auto-reload of one organization: `Options.OrgID` (or `AOTUS_ORG_ID`), else your
first paid organization. They need a user access token, the one `aotus auth
login` stores (`Options.AccessToken` or `AOTUS_ACCESS_TOKEN`); an `aotus_live_` API
key is refused on these routes.

```go
c := aotus.NewClient(aotus.Options{AccessToken: os.Getenv("AOTUS_ACCESS_TOKEN")})

s, _ := c.Billing.Summary(ctx)          // allowance, credits, Capuchin meters (micros)
prices, _ := c.Billing.Prices(ctx)      // public price list, per million tokens
usage, _ := c.Usage.List(ctx, "7d")     // what paid for each model ("" = billing cycle)
p, _ := c.Billing.Credits.Buy(ctx, 25)  // $10 to $2,000; pay with p.ClientSecret, or on the billing page
limit := 20000
c.Billing.AutoReload.Set(ctx, aotus.AutoReloadSettings{
    Enabled: true, ThresholdCents: 500, AmountCents: 2500, MonthlyLimitCents: &limit,
})
```

Refusals from any API call are typed, and all unwrap to `*APIError`
(`Status`, `Code`, `Message`):

| Error | When |
|---|---|
| `*InsufficientBalanceError` | 402: allowance and credits used up (`balance_exhausted`), or no plan to charge (`no_plan`; `NeedsPlan()` is true). `AddCreditsURL`, `UpgradeURL` |
| `*SpendCapError` | 429 `capuchin_limit`: an included-Capuchin window is full (`Window`, `ResetAt`, `CanUseCredits`); or a team member's monthly cap (`member_cap`) |
| `*PlanRequiredError` | 403: the feature needs a paid plan (`UpgradeURL()`) |

## `Client` (hosted API)

`NewClient(Options{...})` and `Client.Run` / `Client.Stream` call a hosted
run endpoint that is not deployed yet. Against the default endpoint they
return an error wrapping `ErrHostedRunUnavailable`. Use `Query` / `Open`.

The rest of the package (runs, sessions, hooks, MCP, sandbox, telemetry,
SARIF/CI helpers) is documented on
[pkg.go.dev](https://pkg.go.dev/github.com/AotusAI/aotus-go).

## Upgrading from v0.1.0

v1.0.0 replaces the v0.1.0 API, which only ever talked to the hosted
endpoint above:

| v0.1.0 | v1.0.0 |
|---|---|
| `NewClient(&Config{...})` returning `(*Client, error)` | `Query` / `Open` with `CLIOptions`. `NewClient(Options{...})` still exists for the hosted API and returns `*Client` |
| `DefaultConfig()` | zero-value `CLIOptions{}` |
| `client.Agent(dir).Run(ctx, p)` | `Query(ctx, p, CLIOptions{Cwd: dir})` |
| `agent.Stream(ctx, p)` | the `events` channel from `Query` / `Open` |
| `agent.Goal(...)`, `GoalOptions`, `GoalResult` | removed |
| `RunResult` | `CLIResult` (`ev.Result`, `sess.LastResult()`) |

Pin `@v0.1.0` if you need the old API.

## Links

- [Aotus CLI](https://aotus.ai/docs/code-agent/cli)
- [Changelog](CHANGELOG.md)

## License

MIT. See [LICENSE](LICENSE).
