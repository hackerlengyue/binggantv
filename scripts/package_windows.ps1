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
    architecture for a DLL that a native process loads.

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

    [string]$OutputDir,

    [switch]$RequireMsi,

    [switch]$DryRun
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$Root = Split-Path -Parent $PSScriptRoot
Set-Location -LiteralPath $Root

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
    $hash = (Get-FileHash -LiteralPath $FilePath -Algorithm SHA256).Hash.ToLowerInvariant()
    $line = "{0}  {1}`n" -f $hash, (Split-Path -Leaf $FilePath)
    $checksumPath = "$FilePath.sha256"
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
    # Resolve through PowerShell: [System.IO.File] resolves relative paths
    # against the process directory, which Set-Location does not change.
    $full = (Resolve-Path -LiteralPath $FilePath).ProviderPath
    $stream = [System.IO.File]::OpenRead($full)
    try {
        if ($stream.Length -lt 0x40) { return $null }
        $reader = New-Object System.IO.BinaryReader($stream)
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

# --- Manifest -------------------------------------------------------------

$manifestPath = Join-Path $Root 'mygo.json'
if (-not (Test-Path -LiteralPath $manifestPath)) {
    throw "mygo.json not found in $Root"
}
$manifest = Get-Content -LiteralPath $manifestPath -Raw -Encoding UTF8 | ConvertFrom-Json

if (-not $Version) {
    $Version = [string]$manifest.version
}
if (-not $Version) {
    throw 'Could not determine the app version; pass -Version.'
}

# These carry what the app reports about its own package: a plain go build has
# no bundle metadata, so without the -X flags below it knows no URL scheme and
# no file extension, and deep links and "open with" stop working. They are read
# from mygo.json so this build agrees with `mygo build`.
$DisplayName = if ($manifest.name) { [string]$manifest.name } else { '饼干TV' }
$BundleId = if ($manifest.identifier) { [string]$manifest.identifier } else { 'com.example.binggantv' }
$UrlSchemes = if ($manifest.urlSchemes) { @($manifest.urlSchemes) -join ',' } else { 'aptv,binggantv,kankan' }
$fileExtensions = @()
foreach ($association in @($manifest.fileAssociations)) {
    if ($association -and $association.ext) { $fileExtensions += @($association.ext) }
}
$FileExtensions = if ($fileExtensions.Count -gt 0) { $fileExtensions -join ',' } else { 'm3u,m3u8,txt,mp4,m4v,mkv,mov,ts,flv,webm,avi' }

# The build tags mirror `mygo build`, as package_macos.sh does on its fallback
# path: mygo_nodownload takes the downloader out of a release binary and
# mygo_noinspector drops the native UI inspector (a debug socket).
$BuildTags = 'mygo_nodownload,mygo_noinspector'

# cmd/go recognizes quotes at the start of an entire linker argument.
function ConvertTo-GoLinkerArgument([string]$Argument) {
    if ($Argument -notmatch '[ \t\r\n]') { return $Argument }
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

$numericVersion = ($Version -split '-')[0]
if ($numericVersion -notmatch '^\d+(\.\d+){0,3}$') {
    $numericVersion = '0.1.0'
}
$versionParts = $numericVersion.Split('.')
while ($versionParts.Count -lt 3) {
    $versionParts += '0'
}
$MsiVersion = ($versionParts[0..2] -join '.')

$DistDir = if ($OutputDir) { $OutputDir } else { Join-Path $Root 'dist' }
$BuildDir = Join-Path $Root "build\windows-$Arch"
# The staging tree lives under build\, not dist\, so dist\ holds only the
# artifacts meant for release (the .zip, the .msi and their checksums) and
# never a loose copy of binggantv.exe that someone might ship by mistake.
$StageDir = Join-Path $Root "build\package-windows-$Arch"
$ExePath = Join-Path $BuildDir 'binggantv.exe'
$GoBuildCommandLine = 'build -trimpath -tags {0} {1} -o {2} .' -f $BuildTags,
    (ConvertTo-WindowsCommandLineArgument "-ldflags=$Ldflags"),
    (ConvertTo-WindowsCommandLineArgument $ExePath)
$WixDir = Join-Path $Root 'build\wix'
$WxsPath = Join-Path $WixDir 'binggantv.wxs'
$ZipPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.zip"
$MsiPath = Join-Path $DistDir "binggantv-$Version-windows-$Arch.msi"
$WixArch = if ($Arch -eq 'amd64') { 'x64' } else { 'arm64' }

# --- Bundled binaries -----------------------------------------------------

if ($env:BUNDLE_FFMPEG -eq '1') {
    if (-not $FFmpegBin) {
        $ffmpegCommand = Get-Command ffmpeg.exe -ErrorAction SilentlyContinue
        if ($ffmpegCommand) { $FFmpegBin = $ffmpegCommand.Source }
    }
    if (-not $FFprobeBin) {
        $ffprobeCommand = Get-Command ffprobe.exe -ErrorAction SilentlyContinue
        if ($ffprobeCommand) { $FFprobeBin = $ffprobeCommand.Source }
    }
}

if ($FFmpegBin -and -not (Test-Path -LiteralPath $FFmpegBin)) {
    throw "FFmpegBin does not exist: $FFmpegBin"
}
if ($FFprobeBin -and -not (Test-Path -LiteralPath $FFprobeBin)) {
    throw "FFprobeBin does not exist: $FFprobeBin"
}
if (-not $FFprobeBin -and $FFmpegBin) {
    $sibling = Join-Path (Split-Path -Parent $FFmpegBin) 'ffprobe.exe'
    if (Test-Path -LiteralPath $sibling) { $FFprobeBin = $sibling }
}
if (-not $FFmpegBin -and $FFprobeBin) {
    $sibling = Join-Path (Split-Path -Parent $FFprobeBin) 'ffmpeg.exe'
    if (Test-Path -LiteralPath $sibling) { $FFmpegBin = $sibling }
}
if ($env:BUNDLE_FFMPEG -eq '1') {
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
    $vendorLibmpv = Join-Path $Root 'vendor\libmpv-2.dll'
    if (Test-Path -LiteralPath $vendorLibmpv) {
        $LibmpvDll = $vendorLibmpv
    }
}
if ($LibmpvDll -and -not (Test-Path -LiteralPath $LibmpvDll)) {
    throw "libmpv DLL does not exist: $LibmpvDll"
}
$hasLibmpv = [bool]$LibmpvDll

# The DLL must be built for the same architecture as binggantv.exe; see
# Get-PeMachine. This is checked before a dry run prints its plan, so a wrong
# DLL is reported even to someone only previewing the build.
if ($hasLibmpv) {
    $machine = Get-PeMachine $LibmpvDll
    if ($null -eq $machine) {
        throw "The libmpv DLL is not a PE image (no PE header): $LibmpvDll"
    }
    $expectedMachine = if ($Arch -eq 'amd64') { 0x8664 } else { 0xAA64 }
    if ($machine -ne $expectedMachine) {
        throw ("The libmpv DLL is built for another architecture (Machine 0x{0:X4}, expected 0x{1:X4} for windows/{2}): {3}. Bundle a windows/{2} build." -f $machine, $expectedMachine, $Arch, $LibmpvDll)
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
    $stageSuffix = if ($stageExtras.Count -gt 0) { ', ' + ($stageExtras -join ', ') } else { '' }
    Write-Host "[dry-run] stage: $StageDir (binggantv.exe$stageSuffix)"
    if ($hasLibmpv) {
        Write-Host "[dry-run] copy $LibmpvDll -> $StageDir\libmpv-2.dll (included in the .msi and the .zip)"
    } else {
        Write-Host '[dry-run] libmpv-2.dll not bundled: pass -LibmpvDll or set LIBMPV_DLL to package it'
    }
    Write-Host "[dry-run] write WiX v4 manifest: $WxsPath"
    Write-Host "[dry-run] Compress-Archive -Path $StageDir\* -DestinationPath $ZipPath  (always, before the .msi)"
    Write-Host "[dry-run] wix build -arch $WixArch -o $MsiPath $WxsPath  (skipped when wix is not installed; a failure only warns unless -RequireMsi)"
    Write-Host "[dry-run] write SHA256 checksums next to the .zip (and .msi when built)"
    return
}

# --- Build ----------------------------------------------------------------

if (-not (Test-Path -LiteralPath $BuildDir)) {
    New-Item -ItemType Directory -Force -Path $BuildDir | Out-Null
}

$previousEnv = @{
    CGO_ENABLED = $env:CGO_ENABLED
    GOOS        = $env:GOOS
    GOARCH      = $env:GOARCH
}
$env:CGO_ENABLED = '0'
$env:GOOS = 'windows'
$env:GOARCH = $Arch
try {
    Write-Step "Building $AppName for windows/$Arch"
    # Pass the encoded command line directly so Windows PowerShell 5.1
    # preserves the quotes cmd/go needs inside -ldflags.
    $goProcess = Start-Process -FilePath 'go' -ArgumentList $GoBuildCommandLine -WorkingDirectory $Root -NoNewWindow -Wait -PassThru
    if ($goProcess.ExitCode -ne 0) {
        throw "go exited with code $($goProcess.ExitCode)"
    }
} finally {
    foreach ($key in $previousEnv.Keys) {
        if ($null -eq $previousEnv[$key]) {
            Remove-Item -Path "Env:$key" -ErrorAction SilentlyContinue
        } else {
            Set-Item -Path "Env:$key" -Value $previousEnv[$key]
        }
    }
}

if (-not (Test-Path -LiteralPath $ExePath)) {
    throw "go build did not produce $ExePath"
}

# --- Stage ----------------------------------------------------------------

Write-Step "Staging $StageDir"
if (Test-Path -LiteralPath $StageDir) {
    Remove-Item -LiteralPath $StageDir -Recurse -Force
}
New-Item -ItemType Directory -Force -Path $StageDir | Out-Null
Copy-Item -LiteralPath $ExePath -Destination (Join-Path $StageDir 'binggantv.exe')

if ($hasFFmpeg -or $hasFFprobe) {
    $binDir = Join-Path $StageDir 'bin'
    New-Item -ItemType Directory -Force -Path $binDir | Out-Null
    if ($hasFFmpeg) { Copy-Item -LiteralPath $FFmpegBin -Destination (Join-Path $binDir 'ffmpeg.exe') }
    if ($hasFFprobe) { Copy-Item -LiteralPath $FFprobeBin -Destination (Join-Path $binDir 'ffprobe.exe') }
}

# libmpv-2.dll goes next to binggantv.exe: that is where the player looks first,
# and the zip picks it up from the staging root automatically.
if ($hasLibmpv) {
    Copy-Item -LiteralPath $LibmpvDll -Destination (Join-Path $StageDir 'libmpv-2.dll')
    Write-Step "Bundled libmpv: $LibmpvDll -> $StageDir\libmpv-2.dll"
}

# --- WiX manifest ---------------------------------------------------------

$upgradeCode = '{7F1D3C2A-9B44-4E6B-8C1D-5A2F0E9D7B31}'
$guidExecutable = '{2C9A6E14-8D3F-4B7A-9E52-1F6B8C0D4A73}'
$guidFFmpeg = '{4E8B1D62-3A75-4C9F-8B21-6D0E5F7A9C48}'
$guidFFprobe = '{9A3F7C25-6B18-4D84-A7E3-2C5B8F1D6E90}'
$guidShortcut = '{5D2E9B47-1C68-4A3F-8E75-B9D0A2F6C318}'
$guidAssociations = '{8B4C1F73-5E29-4D6A-9C38-7A1F0B5E2D64}'
$guidProtocols = '{6C3B8E51-4D27-4A9F-8B63-2E7D1C9A5F40}'
$guidLibmpv = '{C71D4A08-2F63-4B95-8E40-9A6B3D5F1C27}'

$stageXml = [System.Security.SecurityElement]::Escape($StageDir)

# Every component that installs a file under the user profile must key its
# path off HKCU, never off the file itself: with Scope="perUser" the files live
# under LocalAppDataFolder, and ICE38 rejects a component whose key path is a
# file outside a per-machine directory. Each component therefore carries its
# own RegistryValue under HKCU\Software\binggantv as KeyPath.
$bundledComponents = ''
if ($hasFFmpeg) {
    $bundledComponents += @"
      <Component Id="FFmpegComponent" Guid="$guidFFmpeg">
        <File Id="FFmpegExe" Source="$stageXml\bin\ffmpeg.exe" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="FFmpegExe"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
"@
}
if ($hasFFprobe) {
    $bundledComponents += @"
      <Component Id="FFprobeComponent" Guid="$guidFFprobe">
        <File Id="FFprobeExe" Source="$stageXml\bin\ffprobe.exe" />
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
        <File Id="LibmpvDll" Source="$stageXml\libmpv-2.dll" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="LibmpvDll"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
"@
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

$wxs = @'
<?xml version="1.0" encoding="utf-8"?>
<Wix xmlns="http://wixtoolset.org/schemas/v4/wxs">
  <Package Name="饼干TV"
           Manufacturer="binggantv"
           Version="__VERSION__"
           UpgradeCode="__UPGRADE_CODE__"
           Language="1033"
           Scope="perUser"
           Compressed="yes">
    <SummaryInformation Description="饼干TV IPTV player" Manufacturer="binggantv" />
    <MajorUpgrade DowngradeErrorMessage="A newer version of 饼干TV is already installed."
                  AllowSameVersionUpgrades="yes" />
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

    <Feature Id="Main" Title="饼干TV" Level="1">
      <ComponentGroupRef Id="MainComponents" />
      <ComponentGroupRef Id="ShortcutComponents" />
      <ComponentGroupRef Id="RegistryComponents" />
      __BUNDLED_REF__
    </Feature>
  </Package>

  <Fragment>
    <ComponentGroup Id="MainComponents" Directory="INSTALLFOLDER">
      <Component Id="MainExecutable" Guid="__GUID_EXECUTABLE__">
        <File Id="BingganTVExe" Source="__STAGE__\binggantv.exe" />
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
                  Name="饼干TV"
                  Description="饼干TV IPTV player"
                  Target="[INSTALLFOLDER]binggantv.exe"
                  WorkingDirectory="INSTALLFOLDER" />
        <RemoveFolder Id="RemoveProgramMenuDir" Directory="ProgramMenuDir" On="uninstall" />
        <RegistryValue Root="HKCU" Key="Software\binggantv" Name="StartMenuShortcut"
                       Type="integer" Value="1" KeyPath="yes" />
      </Component>
    </ComponentGroup>

    <ComponentGroup Id="RegistryComponents" Directory="INSTALLFOLDER">
      <Component Id="FileAssociations" Guid="__GUID_ASSOCIATIONS__">
        <RegistryKey Root="HKCU" Key="Software\Classes\.m3u">
          <RegistryValue Type="string" Value="binggantv.m3u" KeyPath="yes" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u">
          <RegistryValue Type="string" Value="IPTV Playlist" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u\DefaultIcon">
          <RegistryValue Type="string" Value="[INSTALLFOLDER]binggantv.exe,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\.m3u8">
          <RegistryValue Type="string" Value="binggantv.m3u8" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u8">
          <RegistryValue Type="string" Value="IPTV Playlist" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u8\DefaultIcon">
          <RegistryValue Type="string" Value="[INSTALLFOLDER]binggantv.exe,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv.m3u8\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
      </Component>

      <Component Id="UrlProtocols" Guid="__GUID_PROTOCOLS__">
        <RegistryKey Root="HKCU" Key="Software\Classes\aptv">
          <RegistryValue Type="string" Value="URL:aptv Protocol" KeyPath="yes" />
          <RegistryValue Name="URL Protocol" Type="string" Value="" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\aptv\DefaultIcon">
          <RegistryValue Type="string" Value="[INSTALLFOLDER]binggantv.exe,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\aptv\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv">
          <RegistryValue Type="string" Value="URL:binggantv Protocol" />
          <RegistryValue Name="URL Protocol" Type="string" Value="" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv\DefaultIcon">
          <RegistryValue Type="string" Value="[INSTALLFOLDER]binggantv.exe,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\binggantv\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\kankan">
          <RegistryValue Type="string" Value="URL:kankan Protocol" />
          <RegistryValue Name="URL Protocol" Type="string" Value="" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\kankan\DefaultIcon">
          <RegistryValue Type="string" Value="[INSTALLFOLDER]binggantv.exe,0" />
        </RegistryKey>
        <RegistryKey Root="HKCU" Key="Software\Classes\kankan\shell\open\command">
          <RegistryValue Type="string" Value="&quot;[INSTALLFOLDER]binggantv.exe&quot; &quot;%1&quot;" />
        </RegistryKey>
      </Component>
    </ComponentGroup>
  </Fragment>
</Wix>
'@

$wxs = $wxs.Replace('__VERSION__', $MsiVersion)
$wxs = $wxs.Replace('__UPGRADE_CODE__', $upgradeCode)
$wxs = $wxs.Replace('__GUID_EXECUTABLE__', $guidExecutable)
$wxs = $wxs.Replace('__GUID_SHORTCUT__', $guidShortcut)
$wxs = $wxs.Replace('__GUID_ASSOCIATIONS__', $guidAssociations)
$wxs = $wxs.Replace('__GUID_PROTOCOLS__', $guidProtocols)
$wxs = $wxs.Replace('__STAGE__', $stageXml)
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

New-Item -ItemType Directory -Force -Path $WixDir | Out-Null
$utf8NoBom = New-Object System.Text.UTF8Encoding($false)
[System.IO.File]::WriteAllText($WxsPath, $wxs, $utf8NoBom)
Write-Step "Wrote WiX manifest: $WxsPath"

# --- Zip ------------------------------------------------------------------
# The portable .zip is the artifact that always builds, so it is written
# before the .msi: a missing or failing WiX toolchain must not take the
# portable build down with it.

if (-not (Test-Path -LiteralPath $DistDir)) {
    New-Item -ItemType Directory -Force -Path $DistDir | Out-Null
}
Write-Step "Creating $ZipPath"
Compress-Archive -Path (Join-Path $StageDir '*') -DestinationPath $ZipPath -CompressionLevel Optimal -Force
Write-Sha256 $ZipPath

# --- MSI ------------------------------------------------------------------

# A previous build of this version cannot satisfy -RequireMsi.
foreach ($path in @($MsiPath, "$MsiPath.sha256")) {
    if (Test-Path -LiteralPath $path -PathType Leaf) {
        Remove-Item -LiteralPath $path -Force
    }
}

$wixCommand = Get-Command wix -ErrorAction SilentlyContinue
if ($wixCommand) {
    Write-Step "Building MSI: $MsiPath"
    try {
        Invoke-CommandStep 'wix' @('build', '-arch', $WixArch, '-o', $MsiPath, $WxsPath)
    } catch {
        # WiX needs its extensions, a Windows SDK and a working .NET. A
        # portable-only run treats that as a warning, since the .zip is
        # already complete, but -RequireMsi (the release workflow) must fail
        # rather than publish a release with no installer at all.
        if (Test-Path -LiteralPath $MsiPath -PathType Leaf) {
            Remove-Item -LiteralPath $MsiPath -Force -ErrorAction SilentlyContinue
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
