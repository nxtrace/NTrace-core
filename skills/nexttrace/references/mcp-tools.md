# NextTrace MCP Tools

MCP endpoint: `/mcp` under `nexttrace --deploy --mcp`.

All tools return structured JSON under `structuredContent`.

For every tool, respect the returned or documented `parameters.supported`, `parameters.not_applicable`, and `parameters.not_yet_supported` boundaries. Do not pass unsupported families just because another NextTrace tool accepts them.

Deploy/MCP local probe limits are fixed: `max_hops <= 255`, effective `begin_hop` within `1..max_hops`, and `parallel_requests <= 256`. Normal traceroute and MTU allow at most 63 `queries` per hop; normal traceroute also allows at most 63 effective `max_attempts`, including `NEXTTRACE_MAXATTEMPTS` inheritance. Nonpositive values keep their existing defaults. Excessive values are rejected before DNS or probe initialization, not clamped. MTR ignores `queries` and `max_attempts`; its existing `max_per_hop` and `duration_ms` semantics remain unchanged. These limits do not change ordinary CLI execution.

Deploy login bodies are limited to 8 KiB across JSON and form encodings; oversized bodies return HTTP 413 without a cookie. HTTP request headers must arrive within 5 seconds, the complete request within 30 seconds, and idle keep-alive connections expire after 60 seconds. These are input/idle deadlines, not MCP job durations; no global response write timeout is imposed.

## Tools

### `nexttrace_capabilities`

Lists tools and parameter boundaries. Call this first when the server is reachable.

Respect the capability output when choosing tools. Do not infer that a parameter supported by one tool is available in another.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_capabilities).

### `nexttrace_traceroute`

Runs local NextTrace traceroute.

Supported:

```json
{
  "target": "example.com",
  "protocol": "icmp|tcp|udp",
  "port": 443,
  "queries": 3,
  "max_hops": 30,
  "timeout_ms": 3000,
  "packet_size": 64,
  "tos": 0,
  "parallel_requests": 18,
  "begin_hop": 1,
  "ipv4_only": false,
  "ipv6_only": false,
  "data_provider": "NextTrace-API|IP.SB|IPInfo|IPInfoLocal|IPInsight|ip-api.com|chunzhen|DN42|disable-geoip|ipdb.one",
  "pow_provider": "api.nxtrace.org|sakura",
  "dot_server": "dns.corp.example:853",
  "disable_rdns": false,
  "always_rdns": false,
  "disable_maptrace": true,
  "disable_mpls": false,
  "language": "cn|en",
  "source_address": "192.0.2.10",
  "source_port": 0,
  "source_device": "eth0",
  "icmp_mode": 0,
  "packet_interval": 50,
  "ttl_interval": 300,
  "max_attempts": 0
}
```

`NextTrace-API` is the canonical `data_provider` value for the official API. Requests that select the official API or one of its legacy aliases emit `NextTrace-API` in responses.

`dot_server` accepts `dnssb`, `aliyun`, `dnspod`, `google`, `cloudflare`, or a custom hostname or IP with an optional port (default 853). Use brackets to specify a port on an IPv6 address, for example `[2001:db8::1]:8853`. A bare IPv6 address uses port 853. Hostname labels may contain only ASCII letters, digits, and hyphens. Use Punycode for internationalized hostnames.

The deployment host makes the TLS connection and validates the certificate against the supplied hostname or IP. Target and hop PTR queries in local traceroute, MTR, and MTU use the specified DoT server without falling back to system DNS. GeoIP DNS and speed test endpoint discovery fall back to system DNS by default if a DoT lookup fails.

Output includes `target`, `resolved_ip`, `protocol`, `data_provider`, `language`, `hops[]`, `duration_ms`, and optional `stop_reason`.

`stop_reason.reason` is one of `destination_reached`, `unreachable`, or `max_hops`; use it as the authoritative conclusion instead of comparing the last responder IP with `resolved_ip`. `responses[]` contains human-readable evidence and `markers[]` contains machine markers.

Respect its parameter boundaries. Do not switch from ICMP to TCP/UDP because some hops drop packets; ask or report the limitation first. Keep explicit TCP/UDP ports, and remember omitted ports default to TCP `80` and UDP `33494`.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_traceroute).

### `nexttrace_mtr_report`

Runs bounded MTR and returns aggregated `stats[]` plus optional `path_end`.
Each row includes `dropped`, `gmean_ms`, `jitter_ms`, `jitter_avg_ms`,
`jitter_max_ms`, and `jitter_interarrival_ms`, including zero values. Jitter
compares successful RTTs within each responder row. The first zero jitter counts
in its mean. Interarrival jitter is the mtr-scale accumulator
`I = 15/16 I + jitter`, not the divided RFC estimate. No input parameter is needed
to obtain these fields.

Adds:

- `hop_interval_ms`
- `max_per_hop`

Use this for loss, jitter, and repeated RTT comparison.

Respect its parameter boundaries. Use this for repeated local statistics, not for worldwide probe selection. Do not summarize a lossy intermediate hop as destination failure without checking later hops and final-hop stats.

`path_end` is the server's semantic path boundary, not the reason the MTR session ended. Its shape matches `stop_reason`. A missing `path_end` means the bounded run ended early or no path boundary was established.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_mtr_report).

### `nexttrace_mtr_raw`

Runs bounded MTR raw mode and returns probe records.

Adds:

- `hop_interval_ms`
- `max_per_hop`
- `duration_ms`

If neither `max_per_hop` nor `duration_ms` is set, NextTrace bounds output with a small default and reports a warning.

Respect its parameter boundaries. Raw output is probe-level records, not a final path table. Accept the bounded default or set `max_per_hop` / `duration_ms`; do not request unbounded raw streams through MCP.

Each record can include `response: {kind, description, marker}`. The final optional `path_end` is authoritative; do not infer it from `record.ip == resolved_ip`.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_mtr_raw).

### `nexttrace_mtu_trace`

Runs UDP path-MTU discovery.

Supported:

- `target`
- `port`
- `queries`
- `max_hops`
- `begin_hop`
- `timeout_ms`
- `ttl_interval_ms`
- `ipv4_only`
- `ipv6_only`
- `data_provider`
- `dot_server`
- `disable_rdns`
- `always_rdns`
- `language`
- `source_address`
- `source_port`
- `source_device`

Not applicable:

- `protocol`
- `packet_size`
- `tos`

Respect these boundaries. MTU is UDP-only; do not pass `protocol`, `packet_size`, or `tos`. MTU failure indicates path-MTU discovery could not complete, not that normal traceroute or the destination is necessarily down.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_mtu_trace).

### `nexttrace_speed_test`

Runs a conservative local speed test.

Supported:

- `provider`: `apple` or `cloudflare`
- `max`
- `timeout_ms`
- `threads`
- `latency_count`
- `endpoint_ip`
- `no_metadata`
- `language`
- `dot_server`
- `source_address`
- `source_device`

Respect its parameter boundaries. Use speed test only for bandwidth/latency-to-test-endpoint questions. It is local HTTP transfer testing, not route diagnostics and not Globalping.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_speed_test).

### `nexttrace_annotate_ips`

Annotates IPv4/IPv6 literals in text.

Supported:

- `text`
- `data_provider`
- `timeout_ms`
- `language`
- `ipv4_only`
- `ipv6_only`

Respect its parameter boundaries. This tool annotates IP literals already present in text; it does not resolve domains, run traceroute, or validate reachability.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_annotate_ips).

### `nexttrace_geo_lookup`

Looks up metadata for one IP address.

Supported:

- `query`
- `data_provider`
- `language`

Respect its parameter boundaries. `query` must be an IP address. For a domain, first use a trace or resolver path that returns an IP, then call this tool if a separate GeoIP lookup is still needed.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_geo_lookup).

### `nexttrace_globalping_trace`

Runs a Globalping multi-probe measurement. See [globalping.md](globalping.md).

Supported:

- `target`
- `locations[]`
- `limit`
- `protocol`
- `port`
- `packets`
- `ip_version`

Not applicable:

- local `source_address`
- local `source_device`
- `dot_server`
- `packet_size`
- `tos`
- `ttl_interval`

Respect these boundaries. Summarize per `results[].probe` and verify requested ASN/location constraints against returned probe metadata. Do not use Globalping for local `source_address`, `source_device`, `dot_server`, `packet_size`, `tos`, or TTL-interval experiments.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_globalping_trace).

### `nexttrace_globalping_limits`

Returns current Globalping rate/credit limits. Call this before large multi-location jobs.

Respect its parameter boundaries. This tool takes no target; do not use it as a reachability probe.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_globalping_limits).

### `nexttrace_globalping_get_measurement`

Fetches an existing measurement:

```json
{"measurement_id": "..." }
```

Respect its parameter boundaries. Use it only with a `measurement_id` returned by `nexttrace_globalping_trace`; do not change the original target/location/protocol while polling.

Final answer shape: use [output-templates.md](output-templates.md#nexttrace_globalping_trace).
