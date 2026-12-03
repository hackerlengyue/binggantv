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

    Shared URL schemes (anything other than binggantv and kankan) are installed
    only when no other application owns them, or when the existing handler is
    exactly the command this package writes. The MSI records that command under
    HKCU\Software\binggantv\UrlProtocols and, on uninstall, the winurlhandler
    custom action restores a handler another application installed after us.

    The Windows resource object rsrc_windows_<arch>.syso must live in the
    repository root while `go build` links it, so packaging and the Makefile's
    build-all serialize on build\windows-resource.lock.

    Staging happens in a per-invocation directory under build\, and completed
    artifacts are published atomically under the lock, leaving dist\ with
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

# package_windows.ps1 writes rsrc_windows_<arch>.syso into the repository root
# while `go build` links it, and the Makefile's build-all takes the same lock
# around its Windows build. Both use ONE fixed repo-root path,
# build\windows-resource.lock (also used by scripts/with_windows_resource_lock.sh),
# and lock it with an OS kernel file lock: FileShare.None makes every other
# opener fail with an IOException, and the kernel releases the lock when this
# process exits. A crashed run therefore cannot leave a stale lock behind, and
# no caller ever deletes another caller's freshly acquired lock.
function Enter-WindowsResourceLock {
    $buildRoot = Join-Path $Root 'build'
    [void][System.IO.Directory]::CreateDirectory($buildRoot)
    $lock = Join-Path $buildRoot 'windows-resource.lock'
    $deadline = [DateTime]::UtcNow.AddMinutes(10)
    while ($true) {
        try {
            return [System.IO.File]::Open(
                $lock,
                [System.IO.FileMode]::OpenOrCreate,
                [System.IO.FileAccess]::ReadWrite,
                [System.IO.FileShare]::None)
        } catch [System.IO.IOException] {
            # Only sharing/locking contention is retried. A parameter-binding,
            # permission or path error must surface immediately instead of
            # being mistaken for a busy lock.
            if ([DateTime]::UtcNow -ge $deadline) {
                throw "Timed out waiting for $lock; another packaging or Windows resource build still holds it. Wait for that process to finish or stop it, then retry. The kernel releases the lock automatically when that process exits, so do not delete $lock."
            }
            Start-Sleep -Milliseconds 500
        }
    }
}

function Exit-WindowsResourceLock($LockStream) {
    if ($LockStream) {
        try { $LockStream.Dispose() } catch { }
    }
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

# Validate URL schemes once, up front. The installer helper applies the same
# constraints (RFC 3986 syntax, at most 64 characters), so a scheme that cannot
# be registered must fail here instead of producing an MSI whose custom actions
# the helper would reject at uninstall time.
$ownedUrlSchemes = @('binggantv', 'kankan')
$schemes = $manifestUrlSchemes | ForEach-Object { ([string]$_).ToLowerInvariant() } | Select-Object -Unique
foreach ($scheme in $schemes) {
    if ($scheme.Length -gt 64) {
        throw "Invalid URL scheme in mygo.json: $scheme (URL schemes are limited to 64 characters)"
    }
    if ($scheme -cnotmatch '\A[a-z][a-z0-9+.-]*\z') {
        throw "Invalid URL scheme in mygo.json: $scheme"
    }
}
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
# Every per-invocation input lives under one private work directory: the URL
# scheme helper, the generated .wxs, the resource object, the staged payload and
# the temp archives. Two packagers for the same architecture therefore never
# share or delete each other's inputs. The directory is removed on every exit
# path by the outer try/finally in the build section.
$WorkDir = Join-Path $BuildDir "work-$([guid]::NewGuid().ToString('N'))"
# The staging tree lives under build\, not dist\, so dist\ holds only the
# artifacts meant for release (the .zip, the .msi and their checksums) and
# never a loose copy of binggantv.exe that someone might ship by mistake.
$StageDir = Join-Path $WorkDir 'stage'
$IconDir = Join-Path $WorkDir 'icons'
$UrlHandlerExe = Join-Path $WorkDir 'winurlhandler.exe'
$ExePath = Join-Path $BuildDir 'binggantv.exe'
function New-GoBuildCommandLine([string]$OutputPath) {
    return 'build -trimpath -tags {0} {1} -o {2} .' -f $BuildTags,
        (ConvertTo-WindowsCommandLineArgument "-ldflags=$Ldflags"),
        (ConvertTo-WindowsCommandLineArgument $OutputPath)
}
$GoBuildCommandLine = New-GoBuildCommandLine $ExePath
$WixDir = Join-Path $WorkDir 'wix'
$WixObjDir = Join-Path $WorkDir 'wix-obj'
$WxsPath = Join-Path $WixDir 'binggantv.wxs'
$ZipPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.zip"
$MsiPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.msi"
$WixPdbPath = [System.IO.Path]::ChangeExtension($MsiPath, '.wixpdb')
$WixArch = if ($Arch -eq 'amd64') { 'x64' } else { 'arm64' }

# Public artifacts are never removed before this run has produced a complete
# replacement. A failed build must leave the previous release in dist\, and a
# concurrent packager must never lose an artifact another run just published.
# The Publish section swaps the complete set while the resource lock taken
# before the build is still held, with rollback to backups if any move fails.
$keepWorkDir = $false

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
    Write-Host "[dry-run] build URL scheme helper: $UrlHandlerExe"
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
    Write-Host "[dry-run] wix build -arch $WixArch -intermediateFolder $WixObjDir -bindpath payload=$StageDir -bindpath icons=$IconDir -pdbtype none -o $MsiPath $WxsPath  (skipped when wix is not installed; a failure only warns unless -RequireMsi)"
    Write-Host "[dry-run] write SHA256 checksums next to the .zip (and .msi when built)"
    return
}

# --- Build ----------------------------------------------------------------

$previousEnv = @{
    CGO_ENABLED = $env:CGO_ENABLED
    GOOS        = $env:GOOS
    GOARCH      = $env:GOARCH
}
$resourcePath = Join-Path $Root "rsrc_windows_$Arch.syso"
$resourceTemp = Join-Path $WorkDir 'rsrc.tmp'
$buildExeTemp = Join-Path $WorkDir 'binggantv.exe'
$mygoResource = Join-Path $Root "mygo_windows_$Arch.syso"
$icoPath = Join-Path $IconDir 'binggantv.ico'
$linkedResource = $false
# Hold the cross-tool lock for the ENTIRE build, staging, MSI and publication
# lifecycle, so a concurrent `make clean` can never delete the staged
# executables or a public artifact between two locked phases. build-all takes
# the same lock around its Windows build, so neither build can embed a stale
# resource object or fail when it disappears mid-build. The lock is released
# once, in the outer finally below, after publication finishes.
$resourceLock = Enter-WindowsResourceLock
try {
    [void][System.IO.Directory]::CreateDirectory($BuildDir)
    [void][System.IO.Directory]::CreateDirectory($WorkDir)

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

    if (Test-Path -LiteralPath $mygoResource) {
        throw "Conflicting MyGo resource object: $mygoResource. Remove it before packaging."
    }
    $env:CGO_ENABLED = '0'
    Remove-Item Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
    $generator = Join-Path $PSScriptRoot 'gen_winres_syso.go'
    $icon = Join-Path $Root 'resources/icon.png'
    [void][System.IO.Directory]::CreateDirectory($IconDir)
    $generatorArgs = @($generator, '-ico', $icoPath, $resourceTemp, $Arch, $Version, $DisplayName, $BundleId, $icon) |
        ForEach-Object { ConvertTo-WindowsCommandLineArgument $_ }
    Invoke-GoWithArguments ('run ' + ($generatorArgs -join ' '))
    [System.IO.File]::Delete($resourcePath) # May remain after an interrupted build.
    [System.IO.File]::Move($resourceTemp, $resourcePath)
    $linkedResource = $true

    $env:GOOS = 'windows'
    $env:GOARCH = $Arch
    Write-Step "Building $AppName for windows/$Arch"
    Invoke-GoWithArguments (New-GoBuildCommandLine $buildExeTemp)

    # The MSI custom actions that preserve foreign shared-scheme handlers need
    # this helper. Without the source (for example a fixture that only copies
    # this script) the portable build still works, but -RequireMsi refuses to
    # publish an installer that cannot preserve a foreign handler.
    $urlHandlerSource = Join-Path $PSScriptRoot 'winurlhandler\cmd\winurlhandler'
    if (Test-Path -LiteralPath $urlHandlerSource) {
        Write-Step "Building URL scheme helper for windows/$Arch"
        Invoke-GoWithArguments ('build -trimpath -ldflags "-s -w -H windowsgui" -o ' + (ConvertTo-WindowsCommandLineArgument $UrlHandlerExe) + ' ./scripts/winurlhandler/cmd/winurlhandler')
    } else {
        $UrlHandlerExe = $null
        Write-Warning "URL scheme helper source is missing at $urlHandlerSource; the .msi will not manage shared URL schemes."
    }

    if (-not (Test-Path -LiteralPath $buildExeTemp)) {
        throw "go build did not produce $buildExeTemp"
    }

    # --- Stage ----------------------------------------------------------------

    Write-Step "Staging $StageDir"
    if ([System.IO.Directory]::Exists($StageDir)) {
        [System.IO.Directory]::Delete($StageDir, $true)
    }
    [void][System.IO.Directory]::CreateDirectory($StageDir)
    [System.IO.File]::Copy($buildExeTemp, (Join-Path $StageDir 'binggantv.exe'), $true)
    [System.IO.File]::Copy($buildExeTemp, $ExePath, $true)

if (-not (Test-Path -LiteralPath (Join-Path $StageDir 'binggantv.exe'))) {
    throw "staging did not produce $(Join-Path $StageDir 'binggantv.exe')"
}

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
# Build the archive inside the private work directory. Nothing is written to
# dist\ until the publication step below, so a failure here can never delete or
# disturb an artifact another packager just published.
$zipTemp = Join-Path $WorkDir "binggantv-$Version-windows-$Arch.zip"
Add-Type -AssemblyName System.IO.Compression.FileSystem
# Windows PowerShell can target a .NET Framework that uses backslashes in
# CreateFromDirectory. Write ZIP entry names with portable separators.
$zip = [System.IO.Compression.ZipFile]::Open($zipTemp, 'Create')
try {
    foreach ($file in [System.IO.Directory]::EnumerateFiles($StageDir, '*', 'AllDirectories')) {
        $entry = $file.Substring($StageDir.Length + 1).Replace('\', '/')
        [void][System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $file, $entry)
    }
} finally {
    $zip.Dispose()
}

# The .zip temp is complete at this point. Build the .msi temp too and publish
# both public artifacts together under one lock below, so a missing or failing
# WiX toolchain still leaves a complete portable build without ever exposing a
# half-published pair.
$msiBuilt = $false
if (-not $MsiVersion) {
    if ($RequireMsi) { throw $msiVersionError }
    Write-Warning "$msiVersionError Only the portable ZIP will be built."
} else {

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

# App-owned schemes install unconditionally. Shared schemes (such as aptv://)
# are installed only when unowned, when the existing handler is exactly the
# command this package writes, or when upgrading from a release that predates
# the ownership marker. The marker under Software\binggantv\UrlProtocols
# records the exact command, so a foreign command that merely mentions
# binggantv.exe (for example `"C:\Other\player.exe" --import binggantv.exe`)
# is never mistaken for ours.
#
# Windows Installer removes the registry rows it authored even when another
# application replaced them later, so on uninstall the winurlhandler custom
# action captures the handler before RemoveRegistryValues and restores a
# foreign handler after it.
$protocolSearches = @()
$protocolStateComponents = @()
$protocolActions = @()
$protocolSequence = @()
$protocolSetProperties = @()
# Capture and restore exchange state through the Windows Installer
# [ProductCode] property, which Windows Installer resolves at install time.
# The identifier is therefore scoped to the install transaction instead of
# being baked into the package at build time, and winurlhandler hashes it into
# a file name inside its private per-user state directory.
$urlSchemeTransaction = '[ProductCode]'
# WiX identifiers are limited to 72 characters. The longest generated prefix
# is CaptureUrlSchemeUpgrade_ (24 characters), so an escaped scheme id longer
# than 48 would overflow the longest action identifier. Keep every generated
# prefix at or below this length when adding actions.
$wixIdentifierLimit = 72
$wixLongestActionPrefix = 'CaptureUrlSchemeUpgrade_'
$wixHashedIdPrefix = 'hash_'
$protocolComponents = foreach ($scheme in $schemes) {
    # Escape punctuation distinctly so e.g. a+b and a-b have different IDs.
    $schemeId = $scheme -replace '\+', '_2b' -replace '\.', '_2e' -replace '-', '_2d'
    if (($wixLongestActionPrefix.Length + $schemeId.Length) -gt $wixIdentifierLimit) {
        # Hash the escaped id down to the space the longest prefix leaves, so
        # every emitted identifier stays within WiX's 72-character limit.
        $sha = [System.Security.Cryptography.SHA256]::Create()
        try {
            $hash = $sha.ComputeHash([System.Text.Encoding]::ASCII.GetBytes($scheme))
            $hashLength = $wixIdentifierLimit - $wixLongestActionPrefix.Length - $wixHashedIdPrefix.Length
            $schemeId = $wixHashedIdPrefix + [BitConverter]::ToString($hash).Replace('-', '').Substring(0, $hashLength)
        } finally {
            $sha.Dispose()
        }
    }
    if ($ownedUrlSchemes -contains $scheme) {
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
    } else {
        $schemeProp = 'EXISTING_PROTOCOL_' + $schemeId.ToUpperInvariant()
        $ownProp = 'OWN_PROTOCOL_' + $schemeId.ToUpperInvariant()
        $legacyProp = 'LEGACY_PROTOCOL_' + $schemeId.ToUpperInvariant()
        # A release that predates the ownership marker installed exactly this
        # command. Upgrading may take the handler over only when the live
        # command equals it: any other existing command is a foreign handler,
        # and the upgrade capture/restore actions below put it back after the
        # old product's rows are removed.
        $legacyCommand = '&quot;[LocalAppDataFolder]Programs\binggantv\binggantv.exe&quot; &quot;%1&quot;'
        $condition = "NOT $schemeProp OR ($ownProp AND $schemeProp ~= $ownProp) OR (WIX_UPGRADE_DETECTED AND NOT $ownProp AND $schemeProp ~= $legacyProp)"
        $protocolSearches += @"
    <Property Id="$schemeProp" Secure="yes">
      <RegistrySearch Id="SearchProtocol_$schemeId"
                      Root="HKCR"
                      Key="$scheme\shell\open\command"
                      Type="raw" />
    </Property>
    <Property Id="$ownProp" Secure="yes">
      <RegistrySearch Id="SearchOwnProtocol_$schemeId"
                      Root="HKCU"
                      Key="Software\binggantv\UrlProtocols\$scheme"
                      Type="raw" />
    </Property>
    <CustomAction Id="SetLegacyProtocol_$schemeId" Property="$legacyProp" Value="$legacyCommand" Execute="immediate" />
"@
        # A literal Property table value is never formatted, so
        # [LocalAppDataFolder] would stay literal text and never equal the
        # installed command. The type 51 custom action above is scheduled
        # before CostFinalize (directory properties are resolved by
        # CostInitialize), so the property holds the real expanded path when
        # the component conditions are evaluated.
        $protocolSetProperties += "      <Custom Action=`"SetLegacyProtocol_$schemeId`" Before=`"CostFinalize`" Condition=`"WIX_UPGRADE_DETECTED`" />"
        $protocolStateComponents += @"
      <Component Id="UrlSchemeState_$schemeId" Guid="*" Condition="$condition">
        <RegistryKey Root="HKCU" Key="Software\binggantv\UrlProtocols\$scheme">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" KeyPath="yes" />
        </RegistryKey>
      </Component>
"@
        if ($UrlHandlerExe) {
            $protocolActions += @"
    <CustomAction Id="CaptureUrlSchemeState_$schemeId" BinaryRef="UrlSchemeHandler" ExeCommand="--capture --scheme $scheme --transaction $urlSchemeTransaction" Execute="deferred" Impersonate="yes" Return="check" />
    <CustomAction Id="RestoreUrlSchemeState_$schemeId" BinaryRef="UrlSchemeHandler" ExeCommand="--restore --scheme $scheme --transaction $urlSchemeTransaction" Execute="deferred" Impersonate="yes" Return="check" />
    <CustomAction Id="CaptureUrlSchemeUpgrade_$schemeId" BinaryRef="UrlSchemeHandler" ExeCommand="--capture --scheme $scheme --transaction $urlSchemeTransaction" Execute="immediate" Return="check" />
    <CustomAction Id="RestoreUrlSchemeUpgrade_$schemeId" BinaryRef="UrlSchemeHandler" ExeCommand="--restore --scheme $scheme --transaction $urlSchemeTransaction" Execute="immediate" Return="check" />
    <CustomAction Id="RollbackUrlSchemeState_$schemeId" BinaryRef="UrlSchemeHandler" ExeCommand="--restore --scheme $scheme --transaction $urlSchemeTransaction" Execute="rollback" Impersonate="yes" Return="ignore" />
"@
            # Uninstall: capture before Windows Installer removes the rows this
            # package authored, restore a foreign handler after it. Major
            # upgrade: the immediate capture runs before RemoveExistingProducts
            # (immediate actions do not generate a script entry), the new
            # product installs its own handler, and the restore after
            # InstallFinalize puts a captured foreign command back.
            #
            # ICE63: with MajorUpgrade scheduled afterInstallInitialize,
            # RemoveExistingProducts runs immediately after InstallInitialize
            # and must precede every deferred or rollback (script-generating)
            # custom action. The rollback restore therefore runs immediately
            # after RemoveExistingProducts, before InstallFiles: scheduling it
            # before RemoveExistingProducts violates ICE63, and scheduling it
            # after InstallFiles (as an earlier revision did) leaves the
            # capture unrolled when file copy fails or the user cancels,
            # because the rollback entry was never reached.
            # WiX v4 requires a Condition attribute; inner text on <Custom> is
            # rejected by 4.0.6.
            $protocolSequence += @"
      <Custom Action="CaptureUrlSchemeState_$schemeId" Before="RemoveRegistryValues" Condition="REMOVE~=&quot;ALL&quot;" />
      <Custom Action="RestoreUrlSchemeState_$schemeId" After="RemoveRegistryValues" Condition="REMOVE~=&quot;ALL&quot;" />
      <Custom Action="CaptureUrlSchemeUpgrade_$schemeId" Before="RemoveExistingProducts" Condition="WIX_UPGRADE_DETECTED AND NOT REMOVE~=&quot;ALL&quot;" />
      <Custom Action="RestoreUrlSchemeUpgrade_$schemeId" After="InstallFinalize" Condition="WIX_UPGRADE_DETECTED AND NOT REMOVE~=&quot;ALL&quot;" />
      <Custom Action="RollbackUrlSchemeState_$schemeId" After="RemoveExistingProducts" Condition="WIX_UPGRADE_DETECTED AND NOT REMOVE~=&quot;ALL&quot;" />
"@
        }
        @"
      <Component Id="UrlProtocol_$schemeId" Guid="*" Condition="$condition">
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
}

# The helper binary and the custom actions exist only when the helper could be
# built; the ownership components still install correctly without it, but an
# uninstall would then rely on Windows Installer's unconditional removal.
$urlHandlerBinary = ''
$urlSchemeActions = ''
$urlSchemeSequence = ''
$urlSchemeStateGroup = ''
$urlSchemeStateRef = ''
if ($UrlHandlerExe) {
    $escapedHandler = [System.Security.SecurityElement]::Escape($UrlHandlerExe)
    $urlHandlerBinary = "    <Binary Id=`"UrlSchemeHandler`" SourceFile=`"$escapedHandler`" />"
    if ($protocolActions) {
        $urlSchemeActions = $protocolActions -join [Environment]::NewLine
    }
}
# The legacy-command SetProperty actions are scheduled even when the helper
# binary is missing, so an upgrade can still recognize a pre-marker handler.
if ($protocolSetProperties -or $protocolSequence) {
    $sequenceEntries = @($protocolSetProperties) + @($protocolSequence)
    $urlSchemeSequence = @"
    <InstallExecuteSequence>
$($sequenceEntries -join [Environment]::NewLine)
    </InstallExecuteSequence>
"@
}
if ($protocolStateComponents) {
    $urlSchemeStateGroup = @"
    <ComponentGroup Id="UrlSchemeStateComponents" Directory="INSTALLFOLDER">
$($protocolStateComponents -join [Environment]::NewLine)
    </ComponentGroup>
"@
    $urlSchemeStateRef = '<ComponentGroupRef Id="UrlSchemeStateComponents" />'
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
                  AllowSameVersionUpgrades="yes"
                  Schedule="afterInstallInitialize" />
    <Icon Id="AppIcon" SourceFile="!(bindpath.icons)\binggantv.ico" />
    <Property Id="ARPPRODUCTICON" Value="AppIcon" />
__URL_HANDLER_BINARY__
__URL_SCHEME_ACTIONS__
__PROTOCOL_SEARCHES__
    <MediaTemplate EmbedCab="yes" CompressionLevel="high" />
__URL_SCHEME_SEQUENCE__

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
      __URL_SCHEME_STATE_REF__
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

__URL_SCHEME_STATE_GROUP__
  </Fragment>
</Wix>
'@

$wxs = $wxs.Replace('__VERSION__', $MsiVersion)
$wxs = $wxs.Replace('__UPGRADE_CODE__', $upgradeCode)
$wxs = $wxs.Replace('__GUID_EXECUTABLE__', $guidExecutable)
$wxs = $wxs.Replace('__GUID_SHORTCUT__', $guidShortcut)
$wxs = $wxs.Replace('__ASSOCIATION_COMPONENTS__', ($associationComponents -join [Environment]::NewLine))
$wxs = $wxs.Replace('__PROTOCOL_SEARCHES__', ($protocolSearches -join [Environment]::NewLine))
$wxs = $wxs.Replace('__PROTOCOL_COMPONENTS__', ($protocolComponents -join [Environment]::NewLine))
$wxs = $wxs.Replace('__DISPLAY_NAME__', $displayNameXml)
$wxs = $wxs.Replace('__BUNDLED_GROUP__', $bundledGroup)
$wxs = $wxs.Replace('__BUNDLED_REF__', $bundledRef)
$wxs = $wxs.Replace('__LIBMPV_COMPONENT__', $libmpvComponent)
$wxs = $wxs.Replace('__BIN_FOLDER__', $binFolderXml)
$wxs = $wxs.Replace('__BIN_REMOVE_FOLDERS__', $binRemoveFolders)
$wxs = $wxs.Replace('__URL_HANDLER_BINARY__', $urlHandlerBinary)
$wxs = $wxs.Replace('__URL_SCHEME_ACTIONS__', $urlSchemeActions)
$wxs = $wxs.Replace('__URL_SCHEME_SEQUENCE__', $urlSchemeSequence)
$wxs = $wxs.Replace('__URL_SCHEME_STATE_GROUP__', $urlSchemeStateGroup)
$wxs = $wxs.Replace('__URL_SCHEME_STATE_REF__', $urlSchemeStateRef)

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

$msiTemp = $null
$wixCommand = Get-Command wix -ErrorAction SilentlyContinue
if ($wixCommand) {
    if ($RequireMsi -and -not $UrlHandlerExe) {
        throw "-RequireMsi needs the URL scheme helper at $(Join-Path $WorkDir 'winurlhandler.exe'); restore scripts\winurlhandler and rerun."
    }
    $msiTemp = Join-Path $WorkDir "binggantv-$Version-windows-$Arch.msi"
    Write-Step "Building MSI: $MsiPath"
    try {
        Invoke-CommandStep 'wix' @('build', '-arch', $WixArch, '-intermediateFolder', $WixObjDir, '-bindpath', "payload=$StageDir", '-bindpath', "icons=$IconDir", '-pdbtype', 'none', '-o', $msiTemp, $WxsPath)
        $msiBuilt = $true
    } catch {
        # WiX needs its extensions, a Windows SDK and a working .NET. A
        # portable-only run treats that as a warning, since the .zip temp is
        # complete, but -RequireMsi (the release workflow) must fail rather
        # than publish a release with no installer at all. Nothing this run
        # produced has been published yet, so no public artifact is touched.
        if ($RequireMsi) {
            throw "-RequireMsi was set and building the .msi failed: $_"
        }
        Write-Warning "Building the .msi failed; only the portable .zip will be published: $_"
    }
} else {
    if ($RequireMsi) {
        throw '-RequireMsi was set but wix is not installed (install with: dotnet tool install --global wix --version 4.0.6 --allow-roll-forward)'
    }
    Write-Warning 'wix is not installed; skipping the .msi (install with: dotnet tool install --global wix --version 4.0.6 --allow-roll-forward)'
}
}

# --- Publish --------------------------------------------------------------
# Build the checksums inside the private work directory, then swap the complete
# artifact set while the SAME resource lock held since the build started is
# still active, so a concurrent `make clean` can never delete a staged
# executable or a public artifact in the gap between build and publish.
# Concurrent packagers serialize on that lock too. Existing public files for
# this arch/version are moved aside first and restored if any replacement move
# fails, so a failed publish never leaves a half-replaced release behind.
Write-Sha256 $zipTemp
if ($msiBuilt) {
    Write-Sha256 $msiTemp
}
$publishBackupDir = Join-Path $WorkDir 'publish-backup'
[void][System.IO.Directory]::CreateDirectory($publishBackupDir)
$publishSet = [ordered]@{ $ZipPath = $zipTemp; "$ZipPath.sha256" = "$zipTemp.sha256" }
if ($msiBuilt) {
    $publishSet[$MsiPath] = $msiTemp
    $publishSet["$MsiPath.sha256"] = "$msiTemp.sha256"
}
# Every public path this package owns for this arch/version. Paths in the
# set are replaced; the rest are superseded (a .msi from a ZIP-only run, a
# stray .wixpdb) and removed with the same rollback protection.
$knownPaths = @($ZipPath, "$ZipPath.sha256", $MsiPath, "$MsiPath.sha256", $WixPdbPath)
$backedUp = @()
$installed = @()
try {
    foreach ($path in $knownPaths) {
        if (Test-Path -LiteralPath $path -PathType Leaf) {
            $backup = Join-Path $publishBackupDir ([System.IO.Path]::GetFileName($path))
            [System.IO.File]::Move($path, $backup)
            $backedUp += ,@($path, $backup)
        }
    }
    foreach ($target in $publishSet.Keys) {
        [System.IO.File]::Move($publishSet[$target], $target)
        $installed += $target
    }
} catch {
    $publishError = $_
    $restoreFailed = $false
    foreach ($target in $installed) {
        try {
            if (Test-Path -LiteralPath $target -PathType Leaf) {
                Remove-Item -LiteralPath $target -Force
            }
        } catch {
            $restoreFailed = $true
        }
    }
    foreach ($pair in $backedUp) {
        try {
            if (-not (Test-Path -LiteralPath $pair[0]) -and (Test-Path -LiteralPath $pair[1] -PathType Leaf)) {
                [System.IO.File]::Move($pair[1], $pair[0])
            }
        } catch {
            $restoreFailed = $true
        }
    }
    if ($restoreFailed) {
        # Keep the private work directory: it holds the only remaining copy
        # of the artifacts this run moved aside.
        $keepWorkDir = $true
        throw "publishing the Windows artifacts failed ($publishError), and restoring the previous release did not complete. The previous files are preserved under $publishBackupDir."
    }
    throw "publishing the Windows artifacts failed: $publishError"
}

if (-not (Test-Path -LiteralPath $ZipPath -PathType Leaf)) {
    throw "packaging did not publish $ZipPath"
}
if ($RequireMsi -and -not (Test-Path -LiteralPath $MsiPath -PathType Leaf)) {
    throw "-RequireMsi was set but no .msi was published at $MsiPath"
}
# Record the published artifacts while the resource lock is still held. A
# concurrent `make clean` may remove dist\ the moment the lock is released, so
# rescanning dist\ after the finally block would fail even though publication
# succeeded.
$publishedListing = @(
    foreach ($target in $publishSet.Keys) {
        if (Test-Path -LiteralPath $target -PathType Leaf) {
            Get-Item -LiteralPath $target
        }
    }
)
} finally {
    # Restore the caller's environment and remove the resource object while the
    # lock is still held, then release it exactly once. The WorkDir cleanup
    # follows: every per-invocation input and temporary output is removed on
    # success and failure alike (helper binary, .wxs, resource object and temp
    # archives). Exception: a publish whose rollback could not finish keeps the
    # directory, because it holds the only remaining copy of the previous
    # artifacts.
    foreach ($key in $previousEnv.Keys) {
        if ($null -eq $previousEnv[$key]) {
            Remove-Item -Path "Env:$key" -ErrorAction SilentlyContinue
        } else {
            Set-Item -Path "Env:$key" -Value $previousEnv[$key]
        }
    }
    if ($linkedResource) { [System.IO.File]::Delete($resourcePath) }
    [System.IO.File]::Delete($resourceTemp)
    [System.IO.File]::Delete($buildExeTemp)
    Exit-WindowsResourceLock $resourceLock
    if ([System.IO.Directory]::Exists($WorkDir)) {
        if ($keepWorkDir) {
            Write-Warning "Kept $WorkDir because publishing did not restore the previous artifacts; its publish-backup directory holds them."
        } else {
            try { [System.IO.Directory]::Delete($WorkDir, $true) } catch { }
        }
    }
}

Write-Step 'Done.'
if ($publishedListing) {
    $publishedListing | Format-Table Name, Length, LastWriteTime -AutoSize
}
