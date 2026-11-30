# LiveKit FFI protocol bindings

Generated Go bindings for the pinned LiveKit FFI runtime:

- Runtime: **0.16.0**
- Source: [livekit/rust-sdks](https://github.com/livekit/rust-sdks/tree/d3946c222a6fa9e87912f3fd6264fd9d8c2f19da/livekit-ffi/protocol), revision `d3946c222a6fa9e87912f3fd6264fd9d8c2f19da`
- Protocol files: `livekit-ffi/protocol/*.proto`
- Source archive SHA-256: `080e39dbfcdf1686a2aa9510d9c952c7ca24f8cd18b3a250a106cd7d1b2f5d6d`
- License: [Apache-2.0](LICENSE); upstream attribution in [NOTICE](NOTICE)

Ordinary builds use these checked-in bindings without protobuf generation.
Native binaries are installed separately for the target platform and architecture.
Keep the runtime artifact and protocol bindings pinned together; a newer library
is not validated merely because it loads successfully.

To regenerate, use `protoc` and `protoc-gen-go` with the pinned source. Generator
versions are recorded in the generated file headers. For every protocol file,
provide `--go_opt=M<filename>=github.com/cavos-io/rtp-agent/interface/worker/livekit/ffipb`,
plus `--go_opt=paths=source_relative` and `--go_out` targeting this directory.
Do not edit generated files manually.

When upgrading, review protocol and C ABI changes, regenerate the bindings,
update platform artifact checksums, and rerun transport regression and live-media
checks before adopting the new pin.
