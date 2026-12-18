# RTP Agent

[![Go toolchain](https://img.shields.io/badge/Go-toolchain-00ADD8?logo=go&logoColor=white)](./go.mod)
[![Architecture](https://img.shields.io/badge/Architecture-Hexagonal-0A66C2)](./ARCHITECTURE.md)
[![License](https://img.shields.io/badge/License-MIT-yellow.svg)](./LICENSE)
[![Status](https://img.shields.io/badge/Status-Experimental-orange)](https://github.com/cavos-io/rtp-agent)

Go runtime for developers building realtime voice and multimodal agents. It combines pluggable speech, language model, and avatar providers with a LiveKit worker backend and optional Agora RTC support.

## Why This Project

`rtp-agent` explores a lean, production-friendly agent runtime in Go for real-time voice and multimodal workflows.

Core goals:
- Reduce latency across STT -> LLM -> TTS turn loops.
- Minimize CPU and memory requirements so agents can run on smaller instances.
- Keep architecture modular through ports and adapters, so providers can be swapped quickly.

## Table of Contents

- [Features](#features)
- [Built With](#built-with)
- [Getting Started](#getting-started)
- [Usage](#usage)
- [Test](#test)
- [Documentation](#documentation)
- [Roadmap](#roadmap)
- [Contributing](#contributing)
- [License](#license)
- [Acknowledgments](#acknowledgments)

## Features

- Go-based worker runtime and CLI entrypoint.
- Hexagonal architecture (`adapter`, `core`, `interface`, `library`) for clear separation of concerns.
- Architecture details: [`ARCHITECTURE.md`](./ARCHITECTURE.md).
- [Provider adapters](./adapter) for LLM, STT, TTS, avatar, and other capabilities.
- LiveKit-compatible worker transport and job lifecycle handling.
- Optional Agora RTC worker transport for joining Agora channels directly as an agent.

## Built With

- [Go](https://go.dev/)
- [LiveKit Server SDK for Go](https://github.com/livekit/server-sdk-go)
- [Pion WebRTC](https://github.com/pion/webrtc)

## Getting Started

### Prerequisites

- Use the Go toolchain in [`go.mod`](./go.mod). The [Nix development shell](./flake.nix) supplies CGO and native audio and model dependencies.
- For LiveKit jobs, supply a LiveKit URL, API key, and API secret, plus the models and credentials for your chosen providers. See [runtime configuration](./docs/operations.md#runtime-configuration).
- For private Go modules, configure GitHub access and `GOPRIVATE=github.com/cavos-io/*`.

### Installation

```bash
git clone https://github.com/cavos-io/rtp-agent.git
cd rtp-agent
```

### Configure Worker Options

[`cmd/main.go`](./cmd/main.go) composes the worker through `app.DefaultConfigFromEnv()`. Export `LIVEKIT_URL`, `LIVEKIT_API_KEY`, and `LIVEKIT_API_SECRET` for the LiveKit backend, then configure your provider selection through the environment.

## Usage

From the repository root, run a configured worker:

```bash
nix develop -c go run ./cmd start
```

Use `dev` for development mode or `connect room-name` to execute a local job in a LiveKit room. See [CLI and recording](./docs/operations.md#cli-and-recording).

### Agora RTC Worker Transport

Follow [Agora build and smoke checks](./docs/operations.md#agora-rtc-worker-transport) if your worker joins Agora channels.

## Test

```bash
nix develop -c scripts/go-test-all.sh
```

See [CI and local checks](./docs/operations.md#ci-and-local-checks) for the full gate, fixtures, and command verification limits.

## Documentation

- [Runtime configuration, CLI, and operations](./docs/operations.md)
- [Native LiveKit transport](./docs/features/native-transport.md)
- [Adaptive interruption adapters](./docs/features/adaptive-interruption-adapters.md)
- [Trace attributes and content controls](./docs/features/python-trace-parity.md)
- [Development and parity workflow](./DEVELOPMENT.md)
- [Architecture and extension points](./ARCHITECTURE.md)

## Roadmap

- [ ] End-to-end latency profiling and optimization pass.
- [ ] Lower-memory execution mode for constrained environments.
- [ ] Compatibility layer and integrations for [Pipecat](https://github.com/pipecat-ai/pipecat).
- [ ] Compatibility layer and integrations for [VisionAgent](https://github.com/GetStream/vision-agents).
- [ ] Additional open-source integration target: [Vocode](https://github.com/vocodedev/vocode-core).

## Contributing

Contributions are welcome. Open an issue for bug reports or feature proposals, and submit a PR for improvements.

Repository: https://github.com/cavos-io/rtp-agent

## License

This project is licensed under the MIT License.

See [`LICENSE`](./LICENSE) for details.

## Acknowledgments

- [LiveKit](https://github.com/livekit) for the reference agent model and ecosystem.
- [Pion](https://github.com/pion) for core WebRTC building blocks in Go.
- The broader open-source realtime AI community.
