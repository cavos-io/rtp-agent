# RTP Agent operations

## Runtime configuration

[`cmd/main.go`](../cmd/main.go) uses [`app.DefaultConfigFromEnv`](../app/app.go)
to select providers and create the worker. Export variables before using
`./cmd`. The [starter example](../examples/starter/main.go) also loads an
untracked `.env` and composes its session with Silero VAD and LiveKit Inference.

| Purpose | Variables and source |
| --- | --- |
| LiveKit worker connection | `LIVEKIT_URL`, `LIVEKIT_API_KEY`, and `LIVEKIT_API_SECRET`. Set `LIVEKIT_AGENT_NAME` if dispatch targets a named worker. See the [connection options](../interface/worker/livekit/worker_options.go). |
| Worker backend | `RTP_AGENT_TRANSPORT` defaults to LiveKit. Set it to `agora` for an Agora build. |
| LiveKit room media | `RTP_AGENT_LIVEKIT_TRANSPORT` defaults to Pion. For `native`, follow the [native transport guide](features/native-transport.md). |
| Voice pipeline | Choose capabilities with `RTP_AGENT_STT_PROVIDER`, `RTP_AGENT_LLM_PROVIDER`, `RTP_AGENT_TTS_PROVIDER`, and `RTP_AGENT_VAD_PROVIDER`. Set model and credential values for the selected adapters. Use [the composition code](../app/app.go) for supported names and provider-specific options. |
| Realtime model | `RTP_AGENT_REALTIME_PROVIDER` and `RTP_AGENT_REALTIME_MODEL` select a realtime integration through the same composition code. |
| Acoustic interruption | For the Cavos detector set `RTP_AGENT_INTERRUPTION_PROVIDER=cavos` and configure its gRPC endpoint. See the [adapter guide](features/adaptive-interruption-adapters.md#cavos-v2-local-trial). |

Application consumers can also pass [`WorkerOptions`](../interface/worker/server.go)
and session options directly. Supply provider credentials through your local
environment or deployment secret mechanism.

## CLI and recording

The [CLI](../interface/cli/cli.go) dispatches these commands once the application
has initialized:

| Command | Behavior |
| --- | --- |
| `start` | Run the configured worker. For LiveKit, register with the server and wait for job assignments. |
| `dev` | Run the worker with development logging and auto-reload. |
| `connect room-name [participant-identity] [--record]` | Run an unregistered local job in a LiveKit room. With `--record`, write `audio.ogg` and `session_report.json` under `.tmp/connect-recordings/`. |
| `console` | Run an interactive local session in text or audio mode. |
| `download-files` | Invoke the downloaders registered by available plugins. |
| `eval` | Run configured evaluation judges when the application provides an evaluator. |

For local MP4/AAC recording, build with CGO and the FFmpeg development libraries
(`libavcodec`, `libavformat`, `libavutil`, and `libswresample`), which the
[Nix shell](../flake.nix) supplies:

```sh
nix develop -c go build -tags ffmpeg ./examples/starter
```

The build links FFmpeg in-process and writes `audio.mp4` for local recording. Local reports remain available. The
[`ffmpeg` upload implementation](../interface/worker/report_upload_ffmpeg.go)
disables LiveKit Cloud session-report and recording upload. Use the default
build when verifying Cloud capture. In a recording session, keep the terminal
open after Ctrl+C so the worker can finalize its artifacts.

## Agora RTC worker transport

Use a local Agora Go Server SDK checkout containing the native assets and set
`AGORA_GO_SDK_DIR` to its path. Export `AGORA_APP_ID`, `AGORA_CHANNEL`, and
`AGORA_APP_CERTIFICATE` or `AGORA_TOKEN` for authenticated joins. Use `AGORA_UID`
if the application needs an explicit local identity.

```sh
OUT=.tmp/rtp-agent-agora scripts/build-agora-sdk.sh
export LD_LIBRARY_PATH="$AGORA_GO_SDK_DIR/agora_sdk:${LD_LIBRARY_PATH:-}"
RTP_AGENT_TRANSPORT=agora .tmp/rtp-agent-agora start
```

Run [`scripts/smoke-agora-rtc.sh`](../scripts/smoke-agora-rtc.sh) with the same SDK
and project environment. It builds the tagged worker and prints `Agora RTC
connected` after the join event remains stable for the script's verification
window. Live build and join require the native SDK checkout and project access.
The shell self-tests use simulated SDK and worker behavior.

## Deployment and troubleshooting

Deploy the application that owns the worker entry point and configures its RTC
backend. This repository provides the runtime, CLI, and examples. Its
[CI workflow](../.github/workflows/ci.yml) runs validation on pull requests to
and pushes to `main`.

**TODO:** Identify the consuming application's image, deployment values, and
health or drain checks before documenting its rollout or rollback procedure.

- For registration failures, confirm the LiveKit URL and project credentials.
  For Agora, check the SDK assets and configured channel.
- If a worker registers but its job fails, inspect the session's startup logs
  for missing provider models, credentials, or local model files.
- If a native build uses Pion, check both transport selectors and the library
  path. Use the [native guide](features/native-transport.md#verify-selection-and-troubleshoot)
  for build, selection, and restart diagnostics.
- The [worker HTTP handler](../interface/worker/server.go) serves `/` on the
  worker HTTP port (8081 by default in normal `start` mode). It returns 503
  after a transport connection failure or a failed application health check.
- When an application sets `WorkerOptions.PrometheusPort`, the
  [worker metrics server](../library/telemetry/http_server.go) exposes
  `/metrics`. For trace exporter setup and redaction, see
  [the OpenTelemetry example](../examples/voice_agents/otel_trace/README.md)
  and [trace content controls](features/python-trace-parity.md).

## CI and local checks

```sh
nix develop -c scripts/go-test-all.sh
nix develop -c go tool lefthook run ci
```

The full CI job checks out `livekit/agents` with LFS into `refs/agents` and runs
the architecture, build, full test, and FFmpeg test gates in
[`lefthook.yaml`](../lefthook.yaml). See [DEVELOPMENT.md](../DEVELOPMENT.md#validation)
for parity-specific fixtures and checks. This audit used Go and native libraries
directly for local checks. The Nix wrapper and live worker commands remain
unverified because the audit runner lacked Nix and configured test projects.

## Releases

[`make release`](../Makefile) invokes the [release script](../scripts/release-version.sh),
which requires a clean tree and an unused `vX.Y.Z` version. It updates plugin
versions, makes a local release commit, and creates a local tag. Run
`make release-test` to exercise the release script against a temporary Git
fixture.
