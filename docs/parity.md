# GSXComms parity and verification

The supplied Python v4.1 snapshot is the baseline. Mark each workflow as passed, failed, or unverified. Count a workflow toward the parity target only after its acceptance check passes.

| Workflow | Reference evidence | Implementation and verification |
|---|---|---|
| Startup and Settings | `main.py`, `ui_components.py` | Headless checks cover window layout, presets, sliders, immediate PTT and menu-reader saves, and initial creation of settings beside the EXE. Verify taskbar minimize to tray, restore, and layout at 150% DPI on clean Windows 11. |
| Accent Setup | `accent_setup.py`, `config_manager.py` | Check wizard save, dismissal, Fallback Accent selection, extraction beside the packaged archives, and playback from enabled packs. |
| Commands and menus | `main.py`, `words.json`, Couatl v2 SDK | Check routing, preset order, normalized numbers, readout, and follow-up prompts. Verify disabled options and in-sim menu changes while the desktop or CLI is open. |
| MSFS 2024 and GSX transport | Couatl v2 SDK | PR #33 recorded live desktop and CLI menu commands, GPU, jetway, stairs, catering, and refueling through completion. A forced socket drop verified reconnection, fresh state, and no command replay. Engine recovery passed with an injected event. Live text entry, fuel quantity selection, and a real Couatl restart remain unverified. |
| MSFS 2020 and GSX transport | Couatl v2 SDK | Verify v2 on an installed GSX build with the Remote Control server enabled. |
| PTT, crew audio and muting | `input_mapper.py`, `audio_engine.py`, Couatl v2 SDK | Check service phase feedback, reconnect deduplication, gain, and the mute journal. In a live turnaround, compare GPU, jetway, and stairs audio for actions started from GSXComms and from the in-sim panel. Compare any proposed physical-state signal against both directions of the equipment movement. |
| Recognizers and model management | `stt_engine.py`, `main.py` | Cached Parakeet and Orukeet passed worker restart tests. Existing fixtures cover resumed downloads. Verify fresh auto-download, cancel and retry, speech accuracy with representative recordings, and Voxtral with an authorized API key. |
| Kokoro | `kokoro_tts.py`, `phonemizer_engine.py` | The worker from the extracted ZIP synthesized menu text as 24 kHz PCM on CPU using the pinned model. Verify keyword readout in a live menu and CUDA with a compatible local runtime. |
| Distribution | `scripts/build.ps1`, `scripts/package.ps1` | The ZIP allowlist passed. The user selected an accent pack from a fresh extraction and reached the main window. Both packaged speech workers initialized. Clean Windows 11 coverage remains open. |

Launcher internals and performance benchmarking are outside this workflow checklist.
