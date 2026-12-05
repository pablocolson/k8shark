# Using the MCP server

`k8shark mcp` runs a [Model Context Protocol](https://modelcontextprotocol.io)
server over stdio that exposes the hub's captured traffic to AI agents as
read-only tools. An agent can ask "what's failing right now", "what changed
since the deploy", or "show me the slow Postgres queries" and get answers
computed hub-side instead of paging through raw entries.

## Prerequisite: a reachable hub

The MCP server is a thin relay — it needs the hub's REST API reachable from
the machine the agent runs on:

- **In-cluster install**: `k8shark tap` (deploys and port-forwards) or
  `k8shark proxy` (port-forwards an existing install) open the dashboard.
  For MCP, port-forward the **hub** separately (`kubectl -n k8shark port-forward
  svc/k8shark-hub 8898:8898`) and use its read token. The frontend is not a
  general-purpose API proxy. NetworkPolicy does not restrict port-forward access.
- **Local dev, no cluster**: `make dev` runs a hub plus a demo worker on the
  same address.

## Registering the server

### Claude Code

```bash
claude mcp add k8shark -- k8shark mcp --hub http://localhost:8898
```

### Claude Desktop, Cursor, and other `.mcp.json` clients

`k8shark mcp --print-config` prints a ready-to-paste block (it includes the
token when one is configured):

```bash
k8shark mcp --print-config
```

```json
{
  "mcpServers": {
    "k8shark": {
      "command": "k8shark",
      "args": ["mcp", "--hub", "http://localhost:8898"]
    }
  }
}
```

Paste it into the client's MCP config — `.mcp.json` at the project root for
Cursor/Claude Code, `claude_desktop_config.json` for Claude Desktop.

## Authentication

When the hub has an API token (`hub.apiToken` in the chart — `k8shark tap`
generates one by default), pass it with `--hub-token` or the
`K8SHARK_API_TOKEN` environment variable:

```json
{
  "mcpServers": {
    "k8shark": {
      "command": "k8shark",
      "args": ["mcp", "--hub", "http://localhost:8898"],
      "env": { "K8SHARK_API_TOKEN": "<token>" }
    }
  }
}
```

`k8shark tap` prints the generated token at install time; it also lives in the
`k8shark-api-token` Secret of the release namespace.

## Tools

| Tool | Answers |
|------|---------|
| `get_stats` | Current totals: entries/sec, per-protocol and per-status counts, workers. |
| `get_traffic_summary` | Aggregates per workload/namespace/field: volume, error rate, p50/p95/max latency. See how group counts work below. |
| `get_service_graph` | Directed service dependencies, busiest first. `/api/graph` and the tool default to 50 edges (`limit` clamped to 1–500) and return `totalEdges` before the limit and `truncated` when edges were omitted. |
| `get_timeline` | Bucketed entries/errors/warnings over a time window, with the effective bucket width. |
| `diff_traffic` | What changed between two time windows (volume, error-rate, p95 deltas per group). |
| `find_error_clusters` | Error/warning entries grouped by signature, with example entry IDs. |
| `list_entries` | Filtered entries with newest or slowest ordering and cursor pagination. |
| `get_entry` | One entry's summary, or captured headers, bodies and raw samples with `detail=full`. |
| `get_workers` | Per-node capture status: ring drops, TLS capture, paused state. |
| `list_filter_fields` | The IFL field catalog (call before writing non-trivial filters). |
| `list_namespaces`, `list_workloads` | Observed namespaces/workloads to scope filters. |
| `start_pcap` (`export_pcap`) | Exports buffered traffic as a synthesized PCAP. Available only with `--allow-capture`. Returns the path to `k8shark/captures/latest.pcap` in the user's cache; copy it elsewhere to keep it before another export replaces it. |

All tools except `start_pcap` advertise `readOnlyHint: true`. Unknown
arguments, mistyped values and invalid enum values return a tool error. The
text payload is capped at 100 KB, and JSON results that cannot fit return a
tool error. Sessions negotiating MCP 2025-06-18 or 2025-11-25 also receive
`outputSchema` in tool definitions and `structuredContent` on successful calls.
Stdio request lines must be smaller than 1 MiB. Hub responses are capped at
16 MiB (64 MiB for PCAP and 64 KiB for non-200 responses). Narrow the request
if the cap is exceeded. An explicit PCAP `limit` must be a positive integer;
omit it to export the matching buffer, subject to the response cap.

`list_entries` defaults to 20 entries and accepts limits up to 200. Its result
is an object with `entries`, `nextCursor`, and `truncated`. When more entries
remain, pass `nextCursor` as `cursor` with the original sort, filter and time
bounds. A page may end early to respect the byte cap. An individual record
too large for an empty page uses shorter previews and sets
`previewTruncated`. For newest-first queries, the earlier numeric
`before_seq` argument is still available. `sort=slowest` ranks by
`elapsedMs` descending, breaking ties by descending sequence.

The hub increases `get_timeline`'s bucket width when needed to fit the full
time range. Use the returned `bucketSeconds` for the effective width.

For DNS diagnostics, use `dns.outcome`, `dns.transport`, or `dns.truncated` in
`list_entries` filters. For example, `dns.outcome == "no-reply"` finds queries
with no observed reply, not confirmed timeouts. `pairing` selects one-sided
observations; see the [IFL field reference](ifl.md).

For `/api/summary` and `get_traffic_summary`, `total` counts each matching
entry once. With `groupCountMode: "distinctEndpoints"` (workload or namespace),
traffic between different known groups counts once in each; traffic within the
same group counts once, and unknown groups are omitted. `groupCountMode:
"fieldValue"` counts an entry only if the selected field has a value. Use
`groups[].count / totalContributions` for shares of grouped traffic when the
denominator is nonzero: `totalContributions` sums all group counts before the
group limit, so it can differ from `total`.

## Notes

- stdout carries the JSON-RPC protocol; all logs go to stderr. If you wrap the
  command, don't write to its stdout.
- The `initialize` result includes `instructions` steering agents toward the
  cheap aggregate tools first — no extra prompting needed.

Rank summaries with `sort=count|errors|errorRate|p95|p50` and
`order=desc|asc`. For rate and percentile rankings, `min_count` (REST
`minCount`) excludes groups with fewer samples. `totalGroups` counts eligible
groups and `truncated` indicates that the group limit omitted some. The REST
default is 50 groups and the tool defaults to 25.

`find_error_clusters` calls `GET /api/error-clusters`, which groups errors and
warnings over the full retained snapshot. Pass `since` and `until` for the
current window and `baseline_since` and `baseline_until` (REST
`baselineSince` and `baselineUntil`) to compare against a baseline. Start
times are inclusive and end times are exclusive. Rank by `count` (default),
`new` (latest first occurrence in the selected current window), or `increase`
(current minus baseline count). The response gives the retained timestamp
bounds (null for an empty ring), the number of entries scanned before
filtering, and up to three example IDs per cluster. `baselineStatus` is
`unknown` when the entire baseline is outside or only partly within the
retained span, or when no baseline was supplied.

`diff_traffic` calls `GET /api/traffic/diff`. Use `lookback` (for example
`10m`) for adjacent windows of equal duration ending now, or give all four
bounds (`baseline_since`, `baseline_until`, `current_since`, `current_until`;
REST uses camelCase). Each window includes its start and excludes its end.
`rank_by` (REST `rank`) sorts signed changes descending by `errorRateDelta`
(default), `p95Delta`, or `volumeDelta`. `min_samples` (REST `minCount`)
keeps groups meeting the threshold in either window. For `group_by=http_route`
(REST `groupBy`), the key is `namespace/workload METHOD /path`, without the
query string. The destination label falls back to the pod or service name,
then the IP, when the workload is missing. The baseline, current, and delta objects report `count`,
`errors`, `errorRate` (a fraction), `p50` and `p95` (milliseconds).

Window coverage is `full` within the retained timestamp span, `partial`
where the spans overlap, or `none` where they do not. It uses all retained
traffic, independent of filters. `novelty` is `unknown` when either window has
no coverage. A label of `appeared` or `disappeared` with partial coverage
describes the retained data only.
