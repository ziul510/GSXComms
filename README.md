# GSXComms

GSXComms is a Windows app for controlling GSX ground services in Microsoft Flight Simulator. You can request services by voice or keyboard, hear crew replies in regional accents, and have the GSX menu read aloud.

## Get started

1. Download `GSXComms-<version>-x64.zip` from [GitHub Releases](https://github.com/ziul510/GSXComms/releases), extract it to a writable folder, and run `GSXComms-<version>-x64.exe`.
2. In **Accent Setup**, select at least one voice pack and click **Save**. Pick a **Fallback Accent** and click **Continue**. GSXComms uses an installed accent that matches the aircraft's location when available.
3. On the same PC, enable the Remote Control server in the GSX in-sim panel and start a flight at an airport. Wait for GSXComms to connect, or click **Connect**. Say the service you want to execute or the number of the action in the GSX menu. To type a choice, turn on **Enable keyboard typing** in **Settings**.

## GSX connection and troubleshooting

GSXComms and the `gsxremotecontrol` CLI require a GSX Pro build with Couatl Remote API v2. Both read `remote_server_port` in the `[gsx]` section of `%APPDATA%\Virtuali\CouatlAddons.ini`. The default is `8744`. Set the port in the GSX panel. See the [Couatl v2 SDK reference](<docs/GSX Couatl Remote API v2 SDK Reference.pdf>) for the wire protocol.

- **GSX offline or waiting.** With MSFS and Couatl running, open `http://127.0.0.1:8744/` on the simulator PC. Substitute your configured port. If the page does not load, check the Remote Control server setting in the GSX panel. If Couatl is starting or restarting, wait for GSX to finish loading.
- **Transmission blocked.** Check the separate SimConnect connection and ground-speed display. GSXComms uses simulator telemetry for the transmission speed check and local crew accent selection.
- **Service or menu choice unavailable.** Read the current GSX menu or wait for the service to become available. If the pilot changes the in-sim menu, choose again from the updated page. Follow-up questions can appear in either interface.
- **Connection lost during a request.** Check the service status or the in-sim menu once GSX reconnects before requesting the action again. A request can take effect even if the connection closes before GSX acknowledges it.
- **Equipment audio.** GSXComms uses Couatl’s connection reports, equipment timers, and explicit menu actions for GPU, jetway, and stairs replies. A running timer means the equipment is in use even when GSX lists the action as available. Without a report or direction, the crew alternates after accepted requests, starting with connect. Refreshing the crew clears these estimates.
- **Unexpected deboarding.** Connecting GSXComms subscribes to GSX status. Aircraft integrations can request services independently. For Fenix, check `log-System.txt` for `GSX:Starting automatic deboarding` and `GSX:Calling StartDeboarding service` at the time of the request.

The source build includes `build/gsxremotecontrol.exe`. Press **M** to toggle the current menu, **1** through **9** to select, **0** to close, or **Q** to quit. Start with `--ipc` for the line-based interface. `GET_MENU` reports the current options, disabled flags, and text prompt. `SELECT:<index>` uses a zero-based index. For a text prompt, send `SUBMIT_INPUT:{"gen":7,"text":"Gate A12"}` or `CANCEL_INPUT:7` with the generation returned by `GET_MENU`.

## Speech and settings

GSXComms uses Orukeet by default and downloads the selected local speech model on startup if it isn't installed. Use **Settings** to switch models, change the push-to-talk binding, or enable the Kokoro menu reader.

For cloud recognition, choose the **Mistral** provider in settings and follow the API key setup. GSXComms stores the key in Windows Credential Manager and sends recordings with detected speech to Mistral for transcription. Mistral may use those recordings for training depending on your plan and privacy settings.

GSXComms keeps `user_settings.json`, downloaded models, and extracted voice packs beside the executable by default. Use `--data-dir` to change that folder. Place `words.json` or `accent_mappings.json` there to override the bundled defaults.

## Build from source

On Windows x64, use Go 1.27.0, PowerShell 7, a MinGW-w64 UCRT C compiler, and Rust 1.98.0 with the MSVC x64 build tools. For the Kokoro phonemizer export, use Python 3.12 and the checkpoint and dependencies in the [export manifest](docs/phonemizer-export.json).

```powershell
python scripts/export-phonemizer.py C:\models\best_model.pt build\phonemizer
rustup toolchain install 1.98.0 --profile minimal --target x86_64-pc-windows-msvc
pwsh -File scripts/build.ps1 -PhonemizerDir build\phonemizer
pwsh -File scripts/package.ps1
```

Find `GSXComms-manual-x64.zip` (containing `GSXComms-manual-x64.exe`) and its SHA-256 checksum in `dist/release`. You can also download them as an artifact after running the [Build Windows release workflow](.github/workflows/build.yml) manually. See the [verification matrix](docs/parity.md) for simulator test coverage.

## Special thanks
A special thanks to:
- Aviationist101, for providing me with the icon for the app
- ilanoboy, for helping me with testing on earlier versions

## Licensing

Copyright 2026 ziul510.

- **Code:** the GSXComms source code is licensed under the [Apache License 2.0](LICENSE).
- **Voice packs:** the regional accent packs in [`Accents/`](Accents/README.md) are not covered by Apache-2.0. They are licensed under [CC BY-NC 4.0](Accents/LICENSE). Voice audio generated with ElevenLabs, elevenlabs.io, the recordings were generated on ElevenLabs' free plan, so they may only be used non-commercially and must be attributed to ElevenLabs.

Because the voice packs ship with the app, **GSXComms must not be used commercially while they are included**. To use the code commercially, remove or replace the voice packs in `Accents/` first.

See [third-party notices](THIRD_PARTY_NOTICES) for component licenses.
