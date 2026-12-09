# Copyright 2026 ziul510
# SPDX-License-Identifier: Apache-2.0

param([string]$Tag = 'manual')
$ErrorActionPreference = 'Stop'
if ($Tag -cnotmatch '^[A-Za-z0-9][A-Za-z0-9._-]*$') {
    throw 'The tag contains unsupported filename characters.'
}
Set-Location (Join-Path $PSScriptRoot '..')
$repo = $PWD.Path
$release = New-Item -ItemType Directory -Path 'dist/release' -Force
$exeName = "GSXComms-$Tag-x64.exe"
$zipName = "GSXComms-$Tag-x64.zip"
$zip = Join-Path $release.FullName $zipName
$partial = "$zip.partial"

$packs = @(Get-ChildItem -LiteralPath 'Accents' -File -Filter '*.zip')
if ($packs.Count -ne 8) { throw 'Expected all eight regional accent packs' }
foreach ($step in 1..5) {
    if (!(Test-Path -LiteralPath "tutorial/step$step.png" -PathType Leaf)) { throw "Missing tutorial/step$step.png" }
}
# List runtime files explicitly so stale build outputs cannot enter a release
$files = @(
    Get-Item -LiteralPath 'LICENSE', 'build/THIRD_PARTY_NOTICES'
    Get-Item -LiteralPath 'Accents/LICENSE', 'Accents/README.md'
    Get-Item -LiteralPath 'build/GSXComms.exe', 'build/gsxsimconnect.exe', 'build/gsxmute.exe', 'build/gsxdebug.exe'
    Get-Item -LiteralPath 'build/workers/sherpa/gsxspeech.exe', 'build/workers/sherpa/sherpa-onnx-c-api.dll', 'build/workers/sherpa/onnxruntime.dll'
    Get-Item -LiteralPath 'build/workers/kokoro/gsxspeech.exe', 'build/workers/kokoro/onnxruntime.dll', 'build/workers/kokoro/phonemizer.onnx', 'build/workers/kokoro/phonemizer.json'
    $packs
    foreach ($step in 1..5) { Get-Item -LiteralPath "tutorial/step$step.png" }
)

$stream = [IO.File]::Create($partial)
try {
    $archive = [IO.Compression.ZipArchive]::new($stream, [IO.Compression.ZipArchiveMode]::Create)
    try {
        foreach ($file in $files) {
            $name = [IO.Path]::GetRelativePath($repo, $file.FullName).Replace('\', '/') -creplace '^build/', ''
            # The main executable carries the tag inside the package
            if ($name -ceq 'GSXComms.exe') { $name = $exeName }
            [void][IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file.FullName, $name)
        }
    } finally { $archive.Dispose() }
} finally { $stream.Dispose() }

Move-Item -LiteralPath $partial -Destination $zip -Force
$hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash.ToLowerInvariant()
[IO.File]::WriteAllText("$zip.sha256", "$hash  $zipName" + [char]10, [Text.UTF8Encoding]::new($false))
Get-Item -LiteralPath $zip, "$zip.sha256"
