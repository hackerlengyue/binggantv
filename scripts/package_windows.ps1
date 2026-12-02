#Requires -Version 5.1
<#
.SYNOPSIS
    Builds the binggantv Windows distribution: binggantv.exe, an optional bundled
    ffmpeg/ffprobe, a WiX v4 manifest, an .msi when the wix CLI is installed,
    and a portable .zip with a SHA256 checksum.

.DESCRIPTION
    The executable is built with CGO_ENABLED=0 for windows/<arch> and the
    windowsgui subsystem, with the same build tags and MyGo -X ldflags that
    `mygo build` passes (mygo_nodownload,mygo_noinspector, plus the package
    name/version/identifier/URL schemes/file extensions read from mygo.json).
    Bundled ffmpeg.exe/ffprobe.exe are placed in a bin\ directory next to
    binggantv.exe, following the app's bundled-binary lookup.

    The unified Windows player loads libmpv at run time. When libmpv-2.dll is
    supplied it is copied next to binggantv.exe (where the loader looks first) and
    included in both the .msi and the .zip; without it the app falls back to
    its external-player engines, and this script says so. The DLL's PE header
    is checked against -Arch first, because Windows does not emulate another
    architecture for a DLL that a native process loads. A libmpv build that imports
    vulkan-1.dll needs the matching loader and VulkanRT-License.txt beside it.

    The portable .zip is written before the .msi, so a missing or failing WiX
    toolchain still leaves a complete portable build. By default a missing or
    failing .msi only warns; pass -RequireMsi (as the release workflow does)
    to make it fail the run instead of silently shipping no installer.

    Staging happens under build\package-windows-<arch>\, leaving dist\ with
    release artifacts only.

.PARAMETER Arch
    Windows architecture: amd64 (default) or arm64.

.PARAMETER Version
    Override the version read from mygo.json.

.PARAMETER FFmpegBin
    Explicit ffmpeg.exe to bundle (implies bundling).

.PARAMETER FFprobeBin
    Explicit ffprobe.exe to bundle (implies bundling).

.PARAMETER LibmpvDll
    Explicit libmpv-2.dll to bundle. Defaults to $env:LIBMPV_DLL, then
    vendor\libmpv-2.dll when that file exists. The DLL must match -Arch: its
    PE Machine field (0x8664 for amd64, 0xAA64 for arm64) is checked.

.PARAMETER RequireLibmpv
    Fail if no libmpv DLL can be resolved.

.PARAMETER FetchPlayerRuntimeTo
    Fetch the pinned amd64 player runtime into a new directory, then exit.
    Supply its HTTPS archive URL and digest in LIBMPV_URL and LIBMPV_SHA256.

.PARAMETER FetchFFmpeg
    Also extract ffmpeg and ffprobe when fetching the player runtime. Supply
    the portable essentials ZIP URL and digest in FFMPEG_URL and FFMPEG_SHA256.

.PARAMETER OutputDir
    Output directory (default: dist).

.PARAMETER RequireMsi
    Fail (throw, non-zero exit) when the .msi cannot be produced: wix missing,
    or `wix build` failing. Without it those failures only warn, so a portable
    .zip-only run still succeeds.

.PARAMETER DryRun
    Print what would be done without building, writing or requiring WiX.

.EXAMPLE
    ./scripts/package_windows.ps1 -DryRun

.EXAMPLE
    ./scripts/package_windows.ps1 -Arch amd64 -FFmpegBin C:\ffmpeg\bin\ffmpeg.exe

.EXAMPLE
    ./scripts/package_windows.ps1 -LibmpvDll C:\mpv\libmpv-2.dll

.EXAMPLE
    ./scripts/package_windows.ps1 -RequireMsi
#>
[CmdletBinding()]
param(
    [ValidateSet('amd64', 'arm64')]
    [string]$Arch = 'amd64',

    [string]$Version,

    [string]$FFmpegBin,

    [string]$FFprobeBin,

    [string]$LibmpvDll,

    [switch]$RequireLibmpv,

    [string]$FetchPlayerRuntimeTo,

    [switch]$FetchFFmpeg,

    [string]$OutputDir,

    [switch]$RequireMsi,

    [switch]$DryRun
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$Root = Split-Path -Parent $PSScriptRoot
Set-Location -LiteralPath $Root

# Resolve relative paths directly against $Root via .NET so Windows PowerShell 5.1
# never misinterprets wildcard brackets (e.g. "[test]") in $PWD when checking -LiteralPath.
function Resolve-InputPath([string]$PathValue) {
    if (-not $PathValue) { return $PathValue }
    if ([System.IO.Path]::IsPathRooted($PathValue)) {
        return [System.IO.Path]::GetFullPath($PathValue)
    }
    return [System.IO.Path]::GetFullPath((Join-Path $Root $PathValue))
}

$AppName = 'binggantv'

function Write-Step([string]$Message) {
    Write-Host "==> $Message" -ForegroundColor Cyan
}

function Invoke-CommandStep {
    param(
        [Parameter(Mandatory = $true)][string]$Program,
        [Parameter(Mandatory = $true)][string[]]$Arguments
    )
    if ($DryRun) {
        Write-Host ("[dry-run] {0} {1}" -f $Program, ($Arguments -join ' '))
        return
    }
    & $Program @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "$Program exited with code $LASTEXITCODE"
    }
}

function Write-Sha256([string]$FilePath) {
    $full = Resolve-InputPath $FilePath
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $stream = [System.IO.File]::OpenRead($full)
        try {
            $hash = [System.BitConverter]::ToString($sha.ComputeHash($stream)).Replace('-', '').ToLowerInvariant()
        } finally {
            $stream.Dispose()
        }
    } finally {
        $sha.Dispose()
    }
    $line = "{0}  {1}`n" -f $hash, [System.IO.Path]::GetFileName($full)
    $checksumPath = "$full.sha256"
    $utf8 = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($checksumPath, $line, $utf8)
    Write-Host "SHA256: $line".TrimEnd()
}

# Get-PeMachine reads the Machine field of a PE file's COFF header: 0x8664 for
# amd64, 0xAA64 for arm64. It returns $null for a file that is not a PE image.
# The DLL the player loads must match binggantv.exe: Windows emulates another
# architecture for an executable on arm64, but never for a DLL a native
# process loads, so a wrong-architecture libmpv yields an app that cannot
# start, long after packaging reported success.
function Get-PeMachine([string]$FilePath) {
    $full = Resolve-InputPath $FilePath
    $stream = [System.IO.File]::OpenRead($full)
    try {
        if ($stream.Length -lt 0x40) { return $null }
        $reader = New-Object System.IO.BinaryReader($stream)
        if ($reader.ReadUInt16() -ne 0x5A4D) { return $null } # "MZ"
        $stream.Position = 0x3C
        $eLfanew = $reader.ReadUInt32()
        if ($eLfanew -lt 0x40 -or ($eLfanew + 6) -gt $stream.Length) { return $null }
        $stream.Position = $eLfanew
        if ($reader.ReadUInt32() -ne 0x00004550) { return $null } # "PE\0\0"
        return $reader.ReadUInt16()
    } finally {
        $stream.Dispose()
    }
}

# Return a file offset only if the complete range is backed by bytes in the image.
function Get-PeOffset([long]$Rva, [long]$Size, $Sections, [long]$HeadersSize, [long]$FileSize) {
    if ($Rva + $Size -le $HeadersSize -and $Rva + $Size -le $FileSize) { return $Rva }
    foreach ($section in $Sections) {
        $delta = $Rva - $section.Rva
        if ($delta -ge 0 -and $delta + $Size -le $section.RawSize) {
            $offset = $section.RawOffset + $delta
            if ($offset + $Size -le $FileSize) { return $offset }
        }
    }
    throw "Unmapped PE import RVA $Rva"
}

# The regular and delay-load tables use different descriptor layouts. Both
# terminate with an all-zero descriptor and contain ASCII DLL names by RVA.
function Read-PeImportDirectory($reader, $sections, $headersSize, $imports, $size, [bool]$delayLoad) {
    $stream = $reader.BaseStream
    $stride = if ($delayLoad) { 32 } else { 20 }
    $nameOffset = if ($delayLoad) { 4 } else { 12 }
    if ($imports -eq 0 -and $size -eq 0) { return }
    if ($imports -eq 0 -or $size -lt $stride) { throw 'Invalid PE import directory' }
    for ($i = 0L; $i + $stride -le $size; $i += $stride) {
        $stream.Position = Get-PeOffset ($imports + $i) $stride $sections $headersSize $stream.Length
        $descriptor = $reader.ReadBytes($stride)
        [long]$nameRva = [BitConverter]::ToUInt32($descriptor, $nameOffset)
        if ($nameRva -eq 0) {
            foreach ($b in $descriptor) { if ($b) { throw 'Missing PE import name' } }
            return
        }
        if ($delayLoad -and [BitConverter]::ToUInt32($descriptor, 0) -ne 1) {
            throw 'Expected RVA-based PE32+ delay imports'
        }
        $name = New-Object System.Text.StringBuilder
        for ($n = 0; $n -le 255; $n++) {
            $stream.Position = Get-PeOffset ($nameRva + $n) 1 $sections $headersSize $stream.Length
            $b = $reader.ReadByte()
            if ($b -eq 0) { break }
            if ($b -lt 32 -or $b -gt 126) { throw 'Invalid PE import name' }
            [void]$name.Append([char]$b)
        }
        if ($n -eq 0 -or $n -gt 255) { throw 'Invalid PE import name length' }
        $name.ToString()
    }
    throw 'Unterminated PE import directory'
}

# Read the normal and delay-load PE import directories.
function Get-PeImportNames([string]$FilePath) {
    $stream = [System.IO.File]::OpenRead($FilePath)
    try {
        $reader = New-Object System.IO.BinaryReader($stream)
        $stream.Position = 0x3c
        [long]$pe = $reader.ReadUInt32()
        $stream.Position = $pe + 6
        $sectionCount = $reader.ReadUInt16()
        # A minimal COFF-only fixture has no sections or optional header.
        if ($sectionCount -eq 0 -and $stream.Length -lt $pe + 22) { return }
        $stream.Position = $pe + 20
        $optionalSize = $reader.ReadUInt16()
        if ($optionalSize -eq 0 -and $sectionCount -eq 0) { return }
        $optional = $pe + 24
        $stream.Position = $optional
        if ($reader.ReadUInt16() -ne 0x20b -or $optionalSize -lt 112) { throw 'Invalid PE32+ optional header' }
        $stream.Position = $optional + 60
        $headersSize = $reader.ReadUInt32()
        $stream.Position = $optional + 108
        $directoryCount = $reader.ReadUInt32()
        if ($optionalSize -lt 112 + 8L * $directoryCount) { throw 'Truncated PE data directories' }
        $sections = @(for ($i = 0; $i -lt $sectionCount; $i++) {
            $stream.Position = $optional + $optionalSize + 40 * $i + 12
            [pscustomobject]@{
                Rva = [long]$reader.ReadUInt32()
                RawSize = [long]$reader.ReadUInt32()
                RawOffset = [long]$reader.ReadUInt32()
            }
        })
        foreach ($index in 1, 13) {
            if ($index -ge $directoryCount) { continue }
            $stream.Position = $optional + 112 + 8 * $index
            [long]$imports = $reader.ReadUInt32()
            [long]$size = $reader.ReadUInt32()
            Read-PeImportDirectory $reader $sections $headersSize $imports $size ($index -eq 13)
        }
    } catch {
        throw "Cannot inspect imports of ${FilePath}: $_"
    } finally {
        $stream.Dispose()
    }
}

function Assert-SelfContainedPeBinary([string]$FilePath, [string[]]$BundledImports = @()) {
    $systemDlls = @(
        'kernel32', 'user32', 'gdi32', 'advapi32', 'ws2_32', 'wsock32', 'bcrypt', 'bcryptprimitives',
        'crypt32', 'cryptbase', 'cryptui', 'ole32', 'oleaut32', 'shell32', 'shlwapi', 'shfolder',
        'msvcrt', 'ucrtbase', 'ntdll', 'secur32', 'sechost', 'userenv', 'psapi', 'winmm',
        'avicap32', 'avifil32', 'msvfw32', 'msacm32', 'mfplat', 'mfuuid', 'strmiids', 'vfw32',
        'dxva2', 'd3d11', 'dxgi', 'opengl32', 'glu32', 'cfgmgr32', 'setupapi', 'rpcrt4',
        'version', 'iphlpapi', 'netapi32', 'ncrypt', 'dbghelp', 'imagehlp', 'comctl32', 'comdlg32',
        'imm32', 'dwmapi', 'uxtheme', 'powrprof', 'propsys', 'winhttp', 'wininet', 'normaliz',
        'wldap32', 'dnsapi', 'kernelbase', 'avrt', 'd3d9', 'd3d12', 'd2d1', 'dwrite',
        'mf', 'mfreadwrite', 'oleacc', 'shcore', 'combase', 'dsound', 'ksuser', 'evr',
        'gdiplus', 'msimg32', 'usp10', 'windowscodecs', 'quartz', 'hid', 'd3dcompiler_47', 'mmdevapi',
        'wintrust', 'mswsock', 'wtsapi32', 'urlmon', 'credui', 'xinput1_4', 'dinput8'
    ) | ForEach-Object { "$_.dll" }
    $systemDlls += 'winspool.drv'
    foreach ($dll in (Get-PeImportNames $FilePath)) {
        if ($BundledImports -notcontains $dll -and $systemDlls -notcontains $dll -and $dll -notmatch '^(api|ext)-ms-win-[a-z0-9-]+\.dll$') {
            throw "$FilePath imports non-system DLL $dll. Supply a self-contained static build."
        }
    }
}

# Extract only the requested regular files, after authenticating the entire archive.
function Get-PinnedArchiveFiles([uri]$Url, [string]$Digest, [string]$Directory, [string[]]$Members) {
    if ($Url.Scheme -ne 'https' -or $Digest -notmatch '\A[0-9a-fA-F]{64}\z') {
        throw 'A pinned archive requires an HTTPS URL and a SHA-256 digest.'
    }
    $archive = Join-Path $Directory 'download.tmp'
    try {
        curl.exe --proto '=https' --proto-redir '=https' --globoff -fsSL -o $archive -- $Url.AbsoluteUri
        if ($LASTEXITCODE -ne 0) { throw "Download failed: $Url" }
        if ((Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash -ne $Digest) {
            throw "SHA-256 verification failed: $Url"
        }
        & 7z.exe e '-y' "-o$Directory" $archive @Members
        if ($LASTEXITCODE -ne 0) { throw "Extraction failed: $Url" }
        foreach ($member in $Members) {
            $file = Get-Item -LiteralPath (Join-Path $Directory ([IO.Path]::GetFileName($member)))
            if ($file -isnot [IO.FileInfo] -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
                throw "Expected a regular file for $member"
            }
        }
    } finally {
        [IO.File]::Delete($archive)
    }
}

if ($FetchPlayerRuntimeTo) {
    if ($Arch -ne 'amd64') { throw 'The pinned player runtime is built for amd64.' }
    $dest = (New-Item -ItemType Directory -Path $FetchPlayerRuntimeTo).FullName
    Get-PinnedArchiveFiles $env:LIBMPV_URL $env:LIBMPV_SHA256 $dest @('libmpv-2.dll')
    if ((Get-PeImportNames (Join-Path $dest 'libmpv-2.dll')) -contains 'vulkan-1.dll') {
        $runtime = 'VulkanRT-X64-1.4.363.0-Components'
        Get-PinnedArchiveFiles "https://sdk.lunarg.com/sdk/download/1.4.363.0/windows/$runtime.zip" `
            'a25a927aa8b9f0371048f1861cf88ac3b9bc9b1fb332c42d897c8ab32695769a' $dest `
            @("$runtime/x64/vulkan-1.dll", "$runtime/VulkanRT-License.txt")
    }
    if ($FetchFFmpeg) {
        Get-PinnedArchiveFiles $env:FFMPEG_URL $env:FFMPEG_SHA256 $dest @(
            'ffmpeg-*-essentials_build/bin/ffmpeg.exe', 'ffmpeg-*-essentials_build/bin/ffprobe.exe')
    }
    return
}

# --- Manifest -------------------------------------------------------------

$manifestPath = Join-Path $Root 'mygo.json'
if (-not (Test-Path -LiteralPath $manifestPath)) {
    throw "mygo.json not found in $Root"
}
$manifest = Get-Content -LiteralPath $manifestPath -Raw -Encoding UTF8 | ConvertFrom-Json

if (-not $Version -and $manifest.PSObject.Properties['version']) {
    $Version = [string]$manifest.version
}
if (-not $Version) {
    throw 'Could not determine the app version; pass -Version.'
}

# These carry what the app reports about its own package: a plain go build has
# no bundle metadata, so without the -X flags below it knows no URL scheme and
# no file extension, and deep links and "open with" stop working. They are read
# from mygo.json so this build agrees with `mygo build`.
$DisplayName = if ($manifest.PSObject.Properties['name'] -and $manifest.name) { [string]$manifest.name } else { '饼干TV' }
$BundleId = if ($manifest.PSObject.Properties['identifier'] -and $manifest.identifier) { [string]$manifest.identifier } else { 'com.example.binggantv' }
$manifestUrlSchemes = @()
if ($manifest.PSObject.Properties['urlSchemes'] -and $manifest.urlSchemes) {
    $manifestUrlSchemes = @($manifest.urlSchemes)
}
$UrlSchemes = $manifestUrlSchemes -join ','
$extensionNames = [ordered]@{}
$associations = if ($manifest.PSObject.Properties['fileAssociations']) { $manifest.fileAssociations }
foreach ($association in $associations) {
    if ($association -and $association.PSObject.Properties['ext'] -and $association.ext) {
        foreach ($rawExt in @($association.ext)) {
            $normExt = ([string]$rawExt).Trim().TrimStart('.').ToLowerInvariant()
            if ($normExt -notmatch '\A[a-z0-9]+\z') {
                throw "Invalid file extension in mygo.json: $rawExt"
            }
            if (-not $extensionNames.Contains($normExt)) {
                $extensionNames[$normExt] = if ($association.PSObject.Properties['name'] -and $association.name) {
                    [string]$association.name
                } else { "$normExt file" }
            }
        }
    }
}
$FileExtensions = $extensionNames.Keys -join ','

# The build tags mirror `mygo build`, as package_macos.sh does on its fallback
# path: mygo_nodownload takes the downloader out of a release binary and
# mygo_noinspector drops the native UI inspector (a debug socket).
$BuildTags = 'mygo_nodownload,mygo_noinspector'

# cmd/go recognizes quotes at the start of an entire linker argument.
function ConvertTo-GoLinkerArgument([string]$Argument) {
    if ($Argument -notmatch '[ \t\r\n''"]') { return $Argument }
    if (-not $Argument.Contains("'")) { return "'$Argument'" }
    if (-not $Argument.Contains('"')) { return '"' + $Argument + '"' }
    throw "Cannot quote MyGo linker argument: $Argument"
}

# Encode an argv element for the Windows native command line. Double backslashes
# before a closing or literal quote, and escape any literal double quotes.
function ConvertTo-WindowsCommandLineArgument([string]$Argument) {
    $escaped = $Argument -replace '(\\+)\z', '$1$1' -replace '(\\*)"', '$1$1\"'
    return '"' + $escaped + '"'
}

function New-GoBuildLdflags {
    $flags = @('-s', '-w', '-H', 'windowsgui', '-X', 'github.com/egoist/mygo.production=1')
    foreach ($assignment in @(
            "packageName=$DisplayName",
            "packageVersion=$Version",
            "packageIdentifier=$BundleId",
            "packageURLSchemes=$UrlSchemes",
            "packageFileExtensions=$FileExtensions")) {
        $flags += '-X'
        $flags += ConvertTo-GoLinkerArgument "github.com/egoist/mygo.$assignment"
    }
    if ($env:MYGO_LDFLAGS) { $flags += $env:MYGO_LDFLAGS }
    return $flags -join ' '
}

$Ldflags = New-GoBuildLdflags

# ProductVersion compares only the first three numeric components. Keep release
# suffixes in the ZIP/MSI filenames and the executable's own version.
if ($Version -notmatch '\A[0-9A-Za-z._+-]{1,32}\z') {
    throw "Invalid artifact version: use 1-32 letters, digits, dots, underscores, plus signs or hyphens."
}
$MsiVersion = $null
$numericVersion = ($Version -split '[-+]', 2)[0]
if ($numericVersion -match '\A[0-9]+(?:\.[0-9]+){0,3}\z') {
    $parts = @($numericVersion.Split('.')) + @('0', '0')
    $parsedVersion = [version]'0.0'
    if ([version]::TryParse(($parts[0..2] -join '.'), [ref]$parsedVersion) -and
        $parsedVersion.Major -le 255 -and $parsedVersion.Minor -le 255 -and $parsedVersion.Build -le 65535) {
        $MsiVersion = $parsedVersion.ToString(3)
    }
}
$msiVersionError = "Version '$Version' has no MSI ProductVersion within 255.255.65535."

$DistDir = if ($OutputDir) {
    Resolve-InputPath $OutputDir
} else {
    Join-Path $Root 'dist'
}
$BuildDir = Join-Path $Root "build\windows-$Arch"
# The staging tree lives under build\, not dist\, so dist\ holds only the
# artifacts meant for release (the .zip, the .msi and their checksums) and
# never a loose copy of binggantv.exe that someone might ship by mistake.
$StageDir = Join-Path $Root "build\package-windows-$Arch"
$ExePath = Join-Path $BuildDir 'binggantv.exe'
$GoBuildCommandLine = 'build -trimpath -tags {0} {1} -o {2} .' -f $BuildTags,
    (ConvertTo-WindowsCommandLineArgument "-ldflags=$Ldflags"),
    (ConvertTo-WindowsCommandLineArgument $ExePath)
$WixDir = Join-Path $Root "build\wix-$Arch"
$WxsPath = Join-Path $WixDir 'binggantv.wxs'
$ZipPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.zip"
$MsiPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.msi"
$WixArch = if ($Arch -eq 'amd64') { 'x64' } else { 'arm64' }

# An invalid or missing payload must not leave a previous release with this name.
if (-not $DryRun) {
    $oldWixPdb = [System.IO.Path]::ChangeExtension($MsiPath, '.wixpdb')
    foreach ($path in @($ZipPath, "$ZipPath.sha256", $MsiPath, "$MsiPath.sha256", $oldWixPdb)) {
        if (Test-Path -LiteralPath $path -PathType Leaf) {
            Remove-Item -LiteralPath $path -Force
        }
    }
}

# --- Bundled binaries -----------------------------------------------------

if ($FFmpegBin) {
    $FFmpegBin = Resolve-InputPath $FFmpegBin
    if (-not [System.IO.File]::Exists($FFmpegBin)) {
        throw "FFmpegBin does not exist: $FFmpegBin"
    }
}
if ($FFprobeBin) {
    $FFprobeBin = Resolve-InputPath $FFprobeBin
    if (-not [System.IO.File]::Exists($FFprobeBin)) {
        throw "FFprobeBin does not exist: $FFprobeBin"
    }
}
if (-not $FFmpegBin -and $FFprobeBin) {
    $sibling = Join-Path ([System.IO.Path]::GetDirectoryName($FFprobeBin)) 'ffmpeg.exe'
    if ([System.IO.File]::Exists($sibling)) { $FFmpegBin = $sibling }
}
if ($env:BUNDLE_FFMPEG -eq '1' -and -not $FFmpegBin) {
    $ffmpegCommand = Get-Command ffmpeg.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($ffmpegCommand) { $FFmpegBin = $ffmpegCommand.Source }
}
if (-not $FFprobeBin -and $FFmpegBin) {
    $sibling = Join-Path ([System.IO.Path]::GetDirectoryName($FFmpegBin)) 'ffprobe.exe'
    if ([System.IO.File]::Exists($sibling)) { $FFprobeBin = $sibling }
}
if ($env:BUNDLE_FFMPEG -eq '1') {
    if (-not $FFprobeBin) {
        $ffprobeCommand = Get-Command ffprobe.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($ffprobeCommand) { $FFprobeBin = $ffprobeCommand.Source }
    }
    if (-not $FFmpegBin) { throw 'BUNDLE_FFMPEG=1 but ffmpeg.exe was not found; pass -FFmpegBin.' }
    if (-not $FFprobeBin) { throw 'BUNDLE_FFMPEG=1 but ffprobe.exe was not found; pass -FFprobeBin.' }
}

$hasFFmpeg = [bool]$FFmpegBin
$hasFFprobe = [bool]$FFprobeBin

# --- libmpv (optional) ----------------------------------------------------
# The in-process Windows player loads libmpv-2.dll from the directory of
# binggantv.exe before anything else, so the DLL is copied next to the executable
# rather than into bin\. Bundling is optional: without it the app falls back
# to its external-player engines instead of failing to start.

if (-not $LibmpvDll -and $env:LIBMPV_DLL) {
    $LibmpvDll = $env:LIBMPV_DLL
}
if (-not $LibmpvDll) {
    foreach ($candidate in @(
            (Join-Path $Root "vendor\windows-$Arch\libmpv-2.dll"),
            (Join-Path $Root 'vendor\libmpv-2.dll'))) {
        if ([System.IO.File]::Exists($candidate)) {
            $LibmpvDll = $candidate
            break
        }
    }
}
if ($LibmpvDll) {
    $LibmpvDll = Resolve-InputPath $LibmpvDll
    if (-not [System.IO.File]::Exists($LibmpvDll)) {
        throw "libmpv DLL does not exist: $LibmpvDll"
    }
}
if ($RequireLibmpv -and -not $LibmpvDll) {
    throw '-RequireLibmpv requires libmpv-2.dll. Pass -LibmpvDll or set LIBMPV_DLL.'
}
$hasLibmpv = [bool]$LibmpvDll

# Ship native binaries for the selected target, including helpers discovered
# via PATH or beside an explicit binary. Validate before dry-run or staging.
$expectedMachine = if ($Arch -eq 'amd64') { 0x8664 } else { 0xAA64 }
$vulkanDll = $null
$vulkanLicense = $null
foreach ($binary in @($FFmpegBin, $FFprobeBin, $LibmpvDll)) {
    if (-not $binary) { continue }
    $machine = Get-PeMachine $binary
    if ($null -eq $machine) {
        throw "Bundled binary is not a PE image (no PE header): $binary"
    }
    if ($machine -ne $expectedMachine) {
        throw ("Bundled binary is built for another architecture (Machine 0x{0:X4}, expected 0x{1:X4} for windows/{2}): {3}" -f $machine, $expectedMachine, $Arch, $binary)
    }
    if ($binary -eq $LibmpvDll -and (Get-PeImportNames $binary) -contains 'vulkan-1.dll') {
        $playerDir = [IO.Path]::GetDirectoryName($LibmpvDll)
        $vulkanDll = Join-Path $playerDir 'vulkan-1.dll'
        $vulkanLicense = Join-Path $playerDir 'VulkanRT-License.txt'
        if (-not [IO.File]::Exists($vulkanDll) -or (Get-PeMachine $vulkanDll) -ne $expectedMachine) {
            throw "libmpv requires a matching windows/$Arch vulkan-1.dll alongside $LibmpvDll"
        }
        if (-not [IO.File]::Exists($vulkanLicense)) { throw "Missing Vulkan runtime notice: $vulkanLicense" }
        Assert-SelfContainedPeBinary $vulkanDll
        Assert-SelfContainedPeBinary $LibmpvDll @('vulkan-1.dll')
    } else {
        Assert-SelfContainedPeBinary $binary
    }
}

Write-Step "$AppName $Version - windows/$Arch"
if ($hasFFmpeg) {
    Write-Host "    ffmpeg:  $FFmpegBin"
} else {
    Write-Host '    ffmpeg:  not bundled (set BUNDLE_FFMPEG=1 or pass -FFmpegBin/-FFprobeBin)'
}
if ($hasFFprobe) {
    Write-Host "    ffprobe: $FFprobeBin"
}
if ($hasLibmpv) {
    Write-Host "    libmpv:  $LibmpvDll -> libmpv-2.dll"
} else {
    Write-Host '    libmpv:  not bundled (pass -LibmpvDll, set LIBMPV_DLL, or add vendor\libmpv-2.dll; the app falls back to external players)'
}

if ($DryRun) {
    Write-Host "[dry-run] CGO_ENABLED=0 GOOS=windows GOARCH=$Arch go $GoBuildCommandLine"
    $stageExtras = @()
    if ($hasFFmpeg -or $hasFFprobe) { $stageExtras += 'bin\' }
    if ($hasLibmpv) { $stageExtras += 'libmpv-2.dll' }
    if ($vulkanDll) { $stageExtras += 'vulkan-1.dll', 'VulkanRT-License.txt' }
    $stageSuffix = if ($stageExtras.Count -gt 0) { ', ' + ($stageExtras -join ', ') } else { '' }
    Write-Host "[dry-run] stage: $StageDir (binggantv.exe$stageSuffix)"
    if ($hasLibmpv) {
        Write-Host "[dry-run] copy $LibmpvDll -> $StageDir\libmpv-2.dll (included in the .msi and the .zip)"
    } else {
        Write-Host '[dry-run] libmpv-2.dll not bundled: pass -LibmpvDll or set LIBMPV_DLL to package it'
    }
    Write-Host "[dry-run] archive contents of $StageDir -> $ZipPath (before the .msi)"
    if (-not $MsiVersion) {
        if ($RequireMsi) { throw $msiVersionError }
        Write-Warning "$msiVersionError Only the portable ZIP will be built."
        return
    }
    Write-Host "[dry-run] write WiX v4 manifest: $WxsPath"
    Write-Host "[dry-run] wix build -arch $WixArch -bindpath payload=$StageDir -bindpath icons=$BuildDir -pdbtype none -o $MsiPath $WxsPath  (skipped when wix is not installed; a failure only warns unless -RequireMsi)"
    Write-Host "[dry-run] write SHA256 checksums next to the .zip (and .msi when built)"
    return
}

# --- Build ----------------------------------------------------------------

[void][System.IO.Directory]::CreateDirectory($BuildDir)

function Invoke-GoWithArguments([string]$Arguments) {
    # Pass the encoded command line directly so Windows PowerShell 5.1
    # preserves quotes inside -ldflags and resource metadata.
    $startInfo = New-Object System.Diagnostics.ProcessStartInfo
    $startInfo.FileName = (Get-Command go -CommandType Application | Select-Object -First 1).Source
    $startInfo.WorkingDirectory = $Root
    $startInfo.UseShellExecute = $false
    $startInfo.Arguments = $Arguments
    $goProcess = [System.Diagnostics.Process]::Start($startInfo)
    try {
        $goProcess.WaitForExit()
        if ($goProcess.ExitCode -ne 0) {
            throw "go exited with code $($goProcess.ExitCode)"
        }
    } finally {
        $goProcess.Dispose()
    }
}

$previousEnv = @{
    CGO_ENABLED = $env:CGO_ENABLED
    GOOS        = $env:GOOS
    GOARCH      = $env:GOARCH
}
$resourcePath = Join-Path $Root "rsrc_windows_$Arch.syso"
$resourceTemp = Join-Path $BuildDir "rsrc-$([guid]::NewGuid()).tmp"
$mygoResource = Join-Path $Root "mygo_windows_$Arch.syso"
$icoPath = Join-Path $BuildDir 'binggantv.ico'
$linkedResource = $false
# Keep another packager from mistaking an object still in use for a stale one.
$resourceLock = [IO.File]::Open((Join-Path $BuildDir 'resources.lock'), 'OpenOrCreate', 'ReadWrite', 'None')
try {
    if (Test-Path -LiteralPath $mygoResource) {
        throw "Conflicting MyGo resource object: $mygoResource. Remove it before packaging."
    }
    $env:CGO_ENABLED = '0'
    Remove-Item Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
    $generator = Join-Path $PSScriptRoot 'gen_winres_syso.go'
    $icon = Join-Path $Root 'resources/icon.png'
    $generatorArgs = @($generator, '-ico', $icoPath, $resourceTemp, $Arch, $Version, $DisplayName, $BundleId, $icon) |
        ForEach-Object { ConvertTo-WindowsCommandLineArgument $_ }
    Invoke-GoWithArguments ('run ' + ($generatorArgs -join ' '))
    [System.IO.File]::Delete($resourcePath) # May remain after an interrupted build.
    [System.IO.File]::Move($resourceTemp, $resourcePath)
    $linkedResource = $true

    $env:GOOS = 'windows'
    $env:GOARCH = $Arch
    Write-Step "Building $AppName for windows/$Arch"
    Invoke-GoWithArguments $GoBuildCommandLine
} finally {
    foreach ($key in $previousEnv.Keys) {
        if ($null -eq $previousEnv[$key]) {
            Remove-Item -Path "Env:$key" -ErrorAction SilentlyContinue
        } else {
            Set-Item -Path "Env:$key" -Value $previousEnv[$key]
        }
    }
    if ($linkedResource) { [System.IO.File]::Delete($resourcePath) }
    [System.IO.File]::Delete($resourceTemp)
    $resourceLock.Dispose()
}

if (-not (Test-Path -LiteralPath $ExePath)) {
    throw "go build did not produce $ExePath"
}

# --- Stage ----------------------------------------------------------------

Write-Step "Staging $StageDir"
if ([System.IO.Directory]::Exists($StageDir)) {
    [System.IO.Directory]::Delete($StageDir, $true)
}
[void][System.IO.Directory]::CreateDirectory($StageDir)
[System.IO.File]::Copy($ExePath, (Join-Path $StageDir 'binggantv.exe'), $true)

if ($hasFFmpeg -or $hasFFprobe) {
    $binDir = Join-Path $StageDir 'bin'
    [void][System.IO.Directory]::CreateDirectory($binDir)
    if ($hasFFmpeg) { [System.IO.File]::Copy($FFmpegBin, (Join-Path $binDir 'ffmpeg.exe'), $true) }
    if ($hasFFprobe) { [System.IO.File]::Copy($FFprobeBin, (Join-Path $binDir 'ffprobe.exe'), $true) }
}

# libmpv-2.dll goes next to binggantv.exe: that is where the player looks first,
# and the zip picks it up from the staging root automatically.
if ($hasLibmpv) {
    [System.IO.File]::Copy($LibmpvDll, (Join-Path $StageDir 'libmpv-2.dll'), $true)
    Write-Step "Bundled libmpv: $LibmpvDll -> $StageDir\libmpv-2.dll"
}

if ($vulkanDll) {
    [IO.File]::Copy($vulkanDll, (Join-Path $StageDir 'vulkan-1.dll'), $true)
    [IO.File]::Copy($vulkanLicense, (Join-Path $StageDir 'VulkanRT-License.txt'), $true)
}

# --- Zip ------------------------------------------------------------------
# The portable .zip is the artifact that always builds, so it is written
# before the .msi: a missing or failing WiX toolchain must not take the
# portable build down with it.

[void][System.IO.Directory]::CreateDirectory($DistDir)
Write-Step "Creating $ZipPath"
Add-Type -AssemblyName System.IO.Compression.FileSystem
try {
    # Windows PowerShell can target a .NET Framework that uses backslashes in
    # CreateFromDirectory. Write ZIP entry names with portable separators.
    $zip = [System.IO.Compression.ZipFile]::Open($ZipPath, 'Create')
    try {
        foreach ($file in [System.IO.Directory]::EnumerateFiles($StageDir, '*', 'AllDirectories')) {
            $entry = $file.Substring($StageDir.Length + 1).Replace('\', '/')
            [void][System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $file, $entry)
        }
    } finally {
        $zip.Dispose()
    }
    Write-Sha256 $ZipPath
} catch {
    foreach ($path in @($ZipPath, "$ZipPath.sha256")) {
        if (Test-Path -LiteralPath $path -PathType Leaf) { Remove-Item -LiteralPath $path -Force }
    }
    throw
}

if (-not $MsiVersion) {
    if ($RequireMsi) { throw $msiVersionError }
    Write-Warning "$msiVersionError Skipping the MSI; the portable ZIP is complete."
    return
}

# --- WiX manifest ---------------------------------------------------------

$upgradeCode = '{7F1D3C2A-9B44-4E6B-8C1D-5A2F0E9D7B31}'
$guidExecutable = '{2C9A6E14-8D3F-4B7A-9E52-1F6B8C0D4A73}'
$guidFFmpeg = '{4E8B1D62-3A75-4C9F-8B21-6D0E5F7A9C48}'
$guidFFprobe = '{9A3F7C25-6B18-4D84-A7E3-2C5B8F1D6E90}'
$guidShortcut = '{5D2E9B47-1C68-4A3F-8E75-B9D0A2F6C318}'
$guidLibmpv = '{C71D4A08-2F63-4B95-8E40-9A6B3D5F1C27}'

# Every component that installs a file under the user profile must key its
# path off HKCU, never off the file itself: with Scope="perUser" the files live
# under LocalAppDataFolder, and ICE38 rejects a component whose key path is a
# file outside a per-machine directory. Each component therefore carries its
# own RegistryValue under HKCU\Software\binggantv as KeyPath.
$bundledComponents = ''
if ($hasFFmpeg) {
    $bundledComponents += @"
      <Component Id="FFmpegComponent" Guid="$guidFFmpeg">
        <File Id="FFmpegExe" Source="!(bindpath.payload)\bin\ffmpeg.exe" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="FFmpegExe"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
"@
}
if ($hasFFprobe) {
    $bundledComponents += @"
      <Component Id="FFprobeComponent" Guid="$guidFFprobe">
        <File Id="FFprobeExe" Source="!(bindpath.payload)\bin\ffprobe.exe" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="FFprobeExe"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
"@
}

# ffmpeg/ffprobe are installed into INSTALLFOLDER\bin next to binggantv.exe's
# directory, which is where FindBundledBinary looks first.
$bundledGroup = ''
$bundledRef = ''
if ($bundledComponents) {
    $bundledGroup = @"
    <ComponentGroup Id="BundledComponents" Directory="BinFolder">
$bundledComponents
    </ComponentGroup>
"@
    $bundledRef = '<ComponentGroupRef Id="BundledComponents" />'
}

# libmpv-2.dll belongs in INSTALLFOLDER, next to binggantv.exe, not in bin\.
$libmpvComponent = ''
if ($hasLibmpv) {
    $libmpvComponent = @"
      <Component Id="LibmpvDllComponent" Guid="$guidLibmpv">
        <File Id="LibmpvDll" Source="!(bindpath.payload)\libmpv-2.dll" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="LibmpvDll"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
"@
}

if ($hasLibmpv -and $vulkanDll) {
    $libmpvComponent += @'
      <Component Id="VulkanLoaderComponent" Guid="{841C587B-336C-450D-AFDD-41C0B9C37E66}">
        <File Id="VulkanLoader" Source="!(bindpath.payload)\vulkan-1.dll" />
        <File Id="VulkanLicense" Source="!(bindpath.payload)\VulkanRT-License.txt" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="VulkanLoader"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
'@
}

# ICE64 requires uninstall entries for the directories authored under the
# user profile. RemoveFolder only removes empty directories, including the
# Programs directory if it is no longer in use. BinFolder only exists when
# ffmpeg or ffprobe is bundled.
$binFolderXml = ''
$binRemoveFolders = ''
if ($hasFFmpeg -or $hasFFprobe) {
    $binFolderXml = @'
          <Directory Id="BinFolder" Name="bin" />
'@
    $binRemoveFolders = @'
        <RemoveFolder Id="RemoveBinFolder" Directory="BinFolder" On="uninstall" />
'@
}

# Register a named Open With choice for each supported extension. Its own
# registry value is the component key path, so uninstall preserves other apps.
$associationComponents = foreach ($ext in $extensionNames.Keys) {
    $description = [System.Security.SecurityElement]::Escape($extensionNames[$ext])
    @"
      <Component Id="Association_$ext" Guid="*">
        <RegistryKey Root="HKCU" Key="Software\Classes\.$ext\OpenWithProgids">
          <RegistryValue Name="binggantv.$ext" Type="string" Value="" KeyPath="yes" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.$ext">
          <RegistryValue Type="string" Value="$description" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.$ext\DefaultIcon">
          <RegistryValue Type="string" Value="&quot;[#BingganTVExe]&quot;,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.$ext\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[#BingganTVExe]&quot; &quot;%1&quot;" />
        </RegistryKey>
      </Component>
"@
}

# Each scheme has its own registry key path and derived component GUID.
$schemes = $manifestUrlSchemes | ForEach-Object { ([string]$_).ToLowerInvariant() } | Select-Object -Unique
$protocolComponents = foreach ($scheme in $schemes) {
    if ($scheme -cnotmatch '\A[a-z][a-z0-9+.-]*\z') {
        throw "Invalid URL scheme in mygo.json: $scheme"
    }
    # Escape punctuation distinctly so e.g. a+b and a-b have different IDs.
    $schemeId = $scheme -replace '\+', '_2b' -replace '\.', '_2e' -replace '-', '_2d'
    if ($schemeId.Length -gt 60) {
        # WiX identifiers are limited to 72 characters including the prefix.
        $sha = [System.Security.Cryptography.SHA256]::Create()
        try {
            $hash = $sha.ComputeHash([System.Text.Encoding]::ASCII.GetBytes($scheme))
            $schemeId = 'hash_' + [BitConverter]::ToString($hash).Replace('-', '').Substring(0, 48)
        } finally {
            $sha.Dispose()
        }
    }
    @"
      <Component Id="UrlProtocol_$schemeId" Guid="*">
        <RegistryKey Root="HKCU" Key="Software\Classes\$scheme">
          <RegistryValue Type="string" Value="URL:$scheme Protocol" KeyPath="yes" />
          <RegistryValue Name="URL Protocol" Type="string" Value="" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\$scheme\DefaultIcon">
          <RegistryValue Type="string" Value="&quot;[#BingganTVExe]&quot;,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\$scheme\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
      </Component>
"@
}

$displayNameXml = [System.Security.SecurityElement]::Escape($DisplayName)
$wxs = @'
<?xml version="1.0" encoding="utf-8"?>
<Wix xmlns="http://wixtoolset.org/schemas/v4/wxs">
  <Package Name="__DISPLAY_NAME__"
           Manufacturer="binggantv"
           Version="__VERSION__"
           UpgradeCode="__UPGRADE_CODE__"
           Language="1033"
           Scope="perUser"
           Compressed="yes">
    <SummaryInformation Codepage="936" Description="__DISPLAY_NAME__ IPTV player" Manufacturer="binggantv" />
    <MajorUpgrade DowngradeErrorMessage="A newer version of __DISPLAY_NAME__ is already installed."
                  AllowSameVersionUpgrades="yes" />
    <Icon Id="AppIcon" SourceFile="!(bindpath.icons)\binggantv.ico" />
    <Property Id="ARPPRODUCTICON" Value="AppIcon" />
    <MediaTemplate EmbedCab="yes" CompressionLevel="high" />

    <StandardDirectory Id="LocalAppDataFolder">
      <Directory Id="ProgramsDir" Name="Programs">
        <Directory Id="INSTALLFOLDER" Name="binggantv">
__BIN_FOLDER__
        </Directory>
      </Directory>
    </StandardDirectory>
    <StandardDirectory Id="ProgramMenuFolder">
      <Directory Id="ProgramMenuDir" Name="binggantv" />
    </StandardDirectory>

    <Feature Id="Main" Title="__DISPLAY_NAME__" Level="1">
      <ComponentGroupRef Id="MainComponents" />
      <ComponentGroupRef Id="ShortcutComponents" />
      <ComponentGroupRef Id="RegistryComponents" />
      __BUNDLED_REF__
    </Feature>
  </Package>

  <Fragment>
    <ComponentGroup Id="MainComponents" Directory="INSTALLFOLDER">
      <Component Id="MainExecutable" Guid="__GUID_EXECUTABLE__">
        <File Id="BingganTVExe" Source="!(bindpath.payload)\binggantv.exe" />
        <RemoveFolder Id="RemoveInstallFolder" Directory="INSTALLFOLDER" On="uninstall" />
        <RemoveFolder Id="RemoveProgramsDir" Directory="ProgramsDir" On="uninstall" />
__BIN_REMOVE_FOLDERS__
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="BingganTVExe"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
__LIBMPV_COMPONENT__
    </ComponentGroup>

__BUNDLED_GROUP__

    <ComponentGroup Id="ShortcutComponents">
      <Component Id="StartMenuShortcut" Directory="ProgramMenuDir" Guid="__GUID_SHORTCUT__">
        <Shortcut Id="StartMenuShortcutEntry"
                  Name="__DISPLAY_NAME__"
                  Description="__DISPLAY_NAME__ IPTV player"
                  Target="[INSTALLFOLDER]binggantv.exe"
                  WorkingDirectory="INSTALLFOLDER" />
        <RemoveFolder Id="RemoveProgramMenuDir" Directory="ProgramMenuDir" On="uninstall" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="StartMenuShortcut"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
    </ComponentGroup>

    <ComponentGroup Id="RegistryComponents" Directory="INSTALLFOLDER">
__ASSOCIATION_COMPONENTS__

__PROTOCOL_COMPONENTS__
    </ComponentGroup>
  </Fragment>
</Wix>
'@

$wxs = $wxs.Replace('__VERSION__', $MsiVersion)
$wxs = $wxs.Replace('__UPGRADE_CODE__', $upgradeCode)
$wxs = $wxs.Replace('__GUID_EXECUTABLE__', $guidExecutable)
$wxs = $wxs.Replace('__GUID_SHORTCUT__', $guidShortcut)
$wxs = $wxs.Replace('__ASSOCIATION_COMPONENTS__', ($associationComponents -join [Environment]::NewLine))
$wxs = $wxs.Replace('__PROTOCOL_COMPONENTS__', ($protocolComponents -join [Environment]::NewLine))
$wxs = $wxs.Replace('__DISPLAY_NAME__', $displayNameXml)
$wxs = $wxs.Replace('__BUNDLED_GROUP__', $bundledGroup)
$wxs = $wxs.Replace('__BUNDLED_REF__', $bundledRef)
$wxs = $wxs.Replace('__LIBMPV_COMPONENT__', $libmpvComponent)
$wxs = $wxs.Replace('__BIN_FOLDER__', $binFolderXml)
$wxs = $wxs.Replace('__BIN_REMOVE_FOLDERS__', $binRemoveFolders)

# Backstop: an unsubstituted placeholder would be written into binggantv.wxs and
# only fail later inside WiX with a confusing parse error.
if ($wxs -match '__[A-Z_]+__') {
    throw "Unsubstituted placeholder in the WiX manifest: $($Matches[0])"
}

[void][System.IO.Directory]::CreateDirectory($WixDir)
$utf8NoBom = New-Object System.Text.UTF8Encoding($false)
[System.IO.File]::WriteAllText($WxsPath, $wxs, $utf8NoBom)
Write-Step "Wrote WiX manifest: $WxsPath"

# --- MSI ------------------------------------------------------------------

$wixCommand = Get-Command wix -ErrorAction SilentlyContinue
if ($wixCommand) {
    Write-Step "Building MSI: $MsiPath"
    try {
        Invoke-CommandStep 'wix' @('build', '-arch', $WixArch, '-bindpath', "payload=$StageDir", '-bindpath', "icons=$BuildDir", '-pdbtype', 'none', '-o', $MsiPath, $WxsPath)
    } catch {
        # WiX needs its extensions, a Windows SDK and a working .NET. A
        # portable-only run treats that as a warning, since the .zip is
        # already complete, but -RequireMsi (the release workflow) must fail
        # rather than publish a release with no installer at all.
        if (Test-Path -LiteralPath $MsiPath -PathType Leaf) {
            Remove-Item -LiteralPath $MsiPath -Force
        }
        if ($RequireMsi) {
            throw "-RequireMsi was set and building the .msi failed: $_"
        }
        Write-Warning "Building the .msi failed; the portable .zip is complete: $_"
    }
} else {
    if ($RequireMsi) {
        throw '-RequireMsi was set but wix is not installed (install with: dotnet tool install --global wix --version 4.0.6 --allow-roll-forward)'
    }
    Write-Warning 'wix is not installed; skipping the .msi (install with: dotnet tool install --global wix --version 4.0.6 --allow-roll-forward)'
}

if (-not (Test-Path -LiteralPath $MsiPath -PathType Leaf)) {
    if ($RequireMsi) {
        throw "-RequireMsi was set but no .msi was produced at $MsiPath"
    }
} else {
    Write-Sha256 $MsiPath
}

Write-Step 'Done.'
Get-ChildItem -LiteralPath $DistDir -Filter "binggantv-$Version-windows-$Arch*" |
    Format-Table Name, Length, LastWriteTime -AutoSize
