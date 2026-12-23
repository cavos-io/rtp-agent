# Trace attributes and content controls

Use this reference when integrating an OpenTelemetry backend or updating a
dashboard that reads LiveKit Agents traces. The [OpenTelemetry example](../../examples/voice_agents/otel_trace/README.md)
shows how to configure an exporter and inspect spans from the Go voice pipeline.

## Attribute names

The Go implementation uses the following keys for sensitive trace attributes.
Check dashboard queries and transformations against
[`traces.go`](../../library/telemetry/traces.go) and its
[attribute compatibility test](../../library/telemetry/traces_test.go).

| Content | Key |
| --- | --- |
| Room name | `lk.pii.room_name` |
| User input | `lk.pii.user_input` |
| Agent instructions | `lk.pii.instructions` |
| Chat context | `lk.pii.chat_ctx` |
| Function tool arguments | `lk.pii.function_tool.arguments` |
| User transcript | `lk.pii.user_transcript` |

The compatibility test covers these names. Check span behavior and rendering in
the intended exporter when migrating a dashboard.

## Content controls

[`content_policy.go`](../../library/telemetry/content_policy.go) applies the
policy when the framework starts and updates spans.

| Setting | Effect |
| --- | --- |
| Project redaction | Takes precedence over the allow-PII settings. It filters PII attributes and GenAI content, and redacts exception details. |
| `TracingOptions.AllowPII` | Explicit override for a custom trace provider. A nil value follows `LIVEKIT_TELEMETRY_ALLOW_PII`, which defaults to allowing PII. |
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=false` | Suppresses supported GenAI content attributes and events independently of whether the trace may include PII. |

Usage and timing metadata such as token counts and STT event timing can remain
when content is filtered. The offline [policy tests](../../library/telemetry/traces_test.go)
cover redaction precedence and independent GenAI capture. Live exporter and
dashboard behavior remain unverified in this audit.
