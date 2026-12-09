# GSXComms

GSXComms is a Windows app for controlling GSX ground services in Microsoft Flight Simulator. You can request services by voice or keyboard, hear crew replies in regional accents, and have the GSX menu read aloud.

## Get started

1. Download `GSXComms-<version>-x64.zip` from [GitHub Releases](https://github.com/ziul510/GSXComms/releases), extract it to a writable folder, and run `GSXComms-<version>-x64.exe`.
2. In **Accent Setup**, select at least one voice pack and click **Save**. Pick a **Fallback Accent** and click **Continue**. GSXComms uses an installed accent that matches the aircraft's location when available.
3. Start a flight at an airport and wait for GSXComms to connect, or click **Connect**. Say the service you want to execute or the number of the action in the GSX menu. To type a choice, turn on **Enable keyboard typing** in **Settings**.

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
- **Voice packs:** the regional accent packs in [`Accents/`](Accents/README.md) are not covered by Apache-2.0. They are licensed under [CC BY-NC 4.0](Accents/LICENSE). Voice audio generated with ElevenLabs, elevenlabs.io — the recordings were generated on ElevenLabs' free plan, so they may only be used non-commercially and must be attributed to ElevenLabs.

Because the voice packs ship with the app, **GSXComms must not be used commercially while they are included**. To use the code commercially, remove or replace the voice packs in `Accents/` first.

See [third-party notices](THIRD_PARTY_NOTICES) for component licenses.
