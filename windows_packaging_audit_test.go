package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"binggantv/scripts/winurlhandler"
)

func TestWindowsPackagingAuditResources(t *testing.T) {
	dir := t.TempDir()
	source := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			if (x+y)%2 == 0 {
				source.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			}
		}
	}
	var icon bytes.Buffer
	if err := png.Encode(&icon, source); err != nil {
		t.Fatal(err)
	}
	iconPath := filepath.Join(dir, "source.png")
	wave15Write(t, iconPath, icon.Bytes(), 0600)
	icoPath := filepath.Join(dir, "app.ico")
	object := filepath.Join(dir, "rsrc_windows_amd64.syso")
	gen := exec.Command("go", "run", "./scripts/gen_winres_syso.go", "-ico", icoPath, object, "amd64", "1.2.3", "Test TV", "test.tv", iconPath)
	gen.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate resources: %v\n%s", err, out)
	}
	wave15Write(t, filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0600)
	exe := filepath.Join(dir, "app.exe")
	link := exec.Command("go", "build", "-o", exe, ".")
	link.Dir = dir
	link.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=windows", "GOARCH=amd64", "GO111MODULE=off", "GOWORK=off")
	if out, err := link.CombinedOutput(); err != nil {
		t.Fatalf("link resources: %v\n%s", err, out)
	}
	res := wave15PEResources(t, exe)
	var manifest struct {
		Identity struct {
			Name    string `xml:"name,attr"`
			Version string `xml:"version,attr"`
		} `xml:"assemblyIdentity"`
		Controls struct {
			Name     string `xml:"name,attr"`
			Version  string `xml:"version,attr"`
			Token    string `xml:"publicKeyToken,attr"`
			Arch     string `xml:"processorArchitecture,attr"`
			Language string `xml:"language,attr"`
		} `xml:"dependency>dependentAssembly>assemblyIdentity"`
		OS struct {
			ID string `xml:"Id,attr"`
		} `xml:"compatibility>application>supportedOS"`
		Settings struct {
			DPI           string `xml:"http://schemas.microsoft.com/SMI/2016/WindowsSettings dpiAwareness"`
			LongPathAware string `xml:"http://schemas.microsoft.com/SMI/2016/WindowsSettings longPathAware"`
			CodePage      string `xml:"http://schemas.microsoft.com/SMI/2019/WindowsSettings activeCodePage"`
		} `xml:"application>windowsSettings"`
	}
	if err := xml.Unmarshal(res[24][1], &manifest); err != nil {
		t.Fatal(err)
	}
	controls := manifest.Controls
	if manifest.Identity.Name != "test.tv" || manifest.Identity.Version != "1.2.3.0" ||
		controls.Name != "Microsoft.Windows.Common-Controls" || controls.Version != "6.0.0.0" ||
		controls.Token != "6595b64144ccf1df" || controls.Arch != "*" || controls.Language != "*" ||
		manifest.OS.ID != "{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}" || manifest.Settings.DPI != "PerMonitorV2" ||
		manifest.Settings.LongPathAware != "true" || manifest.Settings.CodePage != "UTF-8" {
		t.Errorf("unexpected manifest: %+v", manifest)
	}

	info := res[16][1]
	for key, value := range map[string]string{
		"OriginalFilename": "binggantv.exe", "InternalName": "binggantv", "CompanyName": "binggantv", "LegalCopyright": "© binggantv",
	} {
		keyBytes := wave15UTF16(key)
		pos := bytes.Index(info, keyBytes)
		start := (pos + len(keyBytes) + 3) &^ 3
		if pos < 0 || start > len(info) || !bytes.HasPrefix(info[start:], wave15UTF16(value)) {
			t.Errorf("VERSIONINFO missing %s=%q", key, value)
		}
	}
	ico, group := wave15Read(t, icoPath), res[14][1]
	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	header := []byte{0, 0, 1, 0, 7, 0}
	if len(ico) < 6+16*len(sizes) || !bytes.HasPrefix(ico, header) || !bytes.HasPrefix(group, header) || len(group) != 6+14*len(sizes) || len(res[3]) != len(sizes) {
		t.Fatal("invalid ICO or RT_GROUP_ICON directory")
	}
	offset := 6 + 16*len(sizes)
	for i, size := range sizes {
		entry := ico[6+i*16 : 6+(i+1)*16]
		grp := group[6+i*14 : 6+(i+1)*14]
		id := uint32(binary.LittleEndian.Uint16(grp[12:]))
		payload := res[3][id]
		if !bytes.Equal(entry[:12], grp[:12]) || id != uint32(i+1) || entry[0] != byte(size) || entry[1] != byte(size) ||
			int(binary.LittleEndian.Uint32(entry[8:])) != len(payload) || int(binary.LittleEndian.Uint32(entry[12:])) != offset ||
			!bytes.HasPrefix(ico[offset:], payload) {
			t.Fatalf("ICO entry %d differs from its linked resource", i)
		}
		img, err := png.Decode(bytes.NewReader(payload))
		if err != nil || img.Bounds().Size() != image.Pt(size, size) {
			t.Fatalf("invalid %dpx image: %v", size, err)
		}
		if size == 16 && color.NRGBAModel.Convert(img.At(0, 0)).(color.NRGBA) != (color.NRGBA{R: 255, A: 128}) {
			t.Error("transparent checkerboard was not area-averaged")
		}
		offset += len(payload)
	}
	if offset != len(ico) {
		t.Errorf("ICO has %d trailing bytes", len(ico)-offset)
	}
}

func TestWindowsPackagingAuditSupplyChain(t *testing.T) {
	script := wave15Read(t, "scripts/package_windows.ps1")
	if !bytes.HasPrefix(script, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("Windows PowerShell 5.1 needs a UTF-8 BOM")
	}
	for _, fragment := range []string{
		"[switch]$RequireLibmpv", "Assert-SelfContainedPeBinary $LibmpvDll", "Assert-SelfContainedPeBinary $vulkanDll",
		`<Property Id="ARPPRODUCTICON" Value="AppIcon"`, "$manifest.PSObject.Properties['name']",
		"$manifest.PSObject.Properties['identifier']", "$manifest.PSObject.Properties['fileAssociations']",
		"$association.PSObject.Properties['ext']", "$association.PSObject.Properties['name']",
		"a25a927aa8b9f0371048f1861cf88ac3b9bc9b1fb332c42d897c8ab32695769a",
	} {
		if !bytes.Contains(script, []byte(fragment)) {
			t.Errorf("missing packager check %q", fragment)
		}
	}
	for _, name := range []string{"ci", "release"} {
		workflow := string(wave15Read(t, ".github/workflows/"+name+".yml"))
		for _, fragment := range []string{
			"https://github.com/shinchiro/mpv-winbuild-cmake/releases/download/20261111/mpv-dev-x86_64-20261111-git-bcde6b93cc.7z",
			"273c079b11ea5575822f972756f4c9a71149a5c10130353abeb8586738938452",
			"https://github.com/GyanD/codexffmpeg/releases/download/9.1/ffmpeg-9.1-essentials_build.zip",
			"b9bbbb3acece000cbeec994f856649354e52c773807841e78908374b24d658fd",
			"-LibmpvDll $env:LIBMPV_DLL -RequireLibmpv",
		} {
			if !strings.Contains(workflow, fragment) {
				t.Errorf("%s workflow missing %q", name, fragment)
			}
		}
	}
}

func TestWindowsPackagingAuditPlayerImports(t *testing.T) {
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable")
	}
	// Move the single ordinary import into PE directory 13 (delay imports).
	delayed := wave34PE("openal32.dll")
	const optional = 0x58
	clear(delayed[optional+120 : optional+128])
	binary.LittleEndian.PutUint32(delayed[optional+112+13*8:], 0x1000)
	binary.LittleEndian.PutUint32(delayed[optional+116+13*8:], 64)
	clear(delayed[0x200:0x240])
	binary.LittleEndian.PutUint32(delayed[0x200:], 1)
	binary.LittleEndian.PutUint32(delayed[0x204:], 0x2000)
	for _, tc := range []struct {
		name        string
		mpv, loader []byte
		want        string
	}{
		{"missing", nil, nil, "-RequireLibmpv requires"},
		{"self-contained", wave34PE("d3d11.dll"), nil, ""},
		{"missing-loader", wave34PE("vulkan-1.dll"), nil, "requires a matching"},
		{"bundled-loader", wave34PE("vulkan-1.dll"), wave34PE("cfgmgr32.dll"), ""},
		{"shared-mpv", wave34PE("libwinpthread-1.dll"), nil, "libwinpthread-1.dll"},
		{"shared-loader", wave34PE("vulkan-1.dll"), wave34PE("libgcc_s_seh-1.dll"), "libgcc_s_seh-1.dll"},
		{"delay-import", delayed, nil, "openal32.dll"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "scripts", "package_windows.ps1")
			wave15Write(t, script, wave15Read(t, "scripts/package_windows.ps1"), 0600)
			wave15Write(t, filepath.Join(dir, "mygo.json"), []byte(`{"version":"1","fileAssociations":[{},{"ext":"mp4"}]}`), 0600)
			args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", script, "-RequireLibmpv", "-DryRun"}
			if tc.mpv != nil {
				mpv := filepath.Join(dir, "libmpv-2.dll")
				wave15Write(t, mpv, tc.mpv, 0600)
				args = append(args, "-LibmpvDll", mpv)
			}
			if tc.loader != nil {
				wave15Write(t, filepath.Join(dir, "vulkan-1.dll"), tc.loader, 0600)
				wave15Write(t, filepath.Join(dir, "VulkanRT-License.txt"), []byte("fixture"), 0600)
			}
			cmd := exec.Command(shell, args...)
			cmd.Env = append(os.Environ(), "BUNDLE_FFMPEG=0", "LIBMPV_DLL=", "TERM=dumb", "NO_COLOR=1")
			out, err := cmd.CombinedOutput()
			if (tc.want == "") != (err == nil) || !strings.Contains(string(out), tc.want) {
				t.Fatalf("dry run: %v\n%s", err, out)
			}
		})
	}
}

func TestWindowsPackagingAuditUrlSchemeValidation(t *testing.T) {
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable")
	}
	// The packager and scripts/winurlhandler must agree: RFC 3986 syntax and at
	// most 64 characters, so the MSI can never carry a scheme the helper will
	// reject at install or uninstall time.
	for _, tc := range []struct {
		name   string
		scheme string
		want   string
	}{
		{"valid-64", "a" + strings.Repeat("b", 63), ""},
		{"too-long-65", "a" + strings.Repeat("b", 64), "limited to 64 characters"},
		{"invalid-syntax", "-not-a-scheme", "Invalid URL scheme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "scripts", "package_windows.ps1")
			wave15Write(t, script, wave15Read(t, "scripts/package_windows.ps1"), 0600)
			manifest := fmt.Sprintf(`{"name":"Test TV","version":"1.2.3","urlSchemes":[%q],"fileAssociations":[]}`, tc.scheme)
			wave15Write(t, filepath.Join(dir, "mygo.json"), []byte(manifest), 0600)
			cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", script, "-DryRun")
			cmd.Env = append(os.Environ(), "BUNDLE_FFMPEG=0", "LIBMPV_DLL=", "TERM=dumb", "NO_COLOR=1")
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid scheme rejected: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("scheme %q was not rejected with %q: %v\n%s", tc.scheme, tc.want, err, out)
			}
		})
	}
}

func TestWindowsPackagingAuditUrlSchemeOwnership(t *testing.T) {
	const installed = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	for _, tc := range []struct {
		name     string
		existing string
		expected string
		owned    bool
	}{
		{"exact", installed, installed, true},
		{"case-insensitive-path", `"c:\users\ME\appdata\local\programs\BINGGANTV\binggantv.EXE" "%1"`, installed, true},
		{"foreign-mentions-name", `"C:\OtherPlayer\player.exe" --import binggantv.exe "%1"`, installed, false},
		{"foreign-command", `"C:\OtherPlayer\player.exe" "%1"`, installed, false},
		{"trailing-space", installed + " ", installed, false},
		{"missing", "", installed, false},
	} {
		if got := winurlhandler.Owned(tc.existing, tc.expected); got != tc.owned {
			t.Errorf("%s: Owned(%q, %q) = %v, want %v", tc.name, tc.existing, tc.expected, got, tc.owned)
		}
	}

	for _, tc := range []struct {
		name    string
		present bool
		command string
		marker  string
		restore bool
	}{
		{"foreign-takeover", true, `"C:\OtherPlayer\player.exe" "%1"`, installed, true},
		{"still-owned", true, installed, installed, false},
		{"owned-different-case", true, installed, strings.ToUpper(installed), false},
		{"no-live-handler", false, "", installed, false},
		{"no-marker", true, `"C:\OtherPlayer\player.exe" "%1"`, "", true},
		{"empty-command-after-removal", true, "", installed, true},
	} {
		if got := winurlhandler.NeedsRestoreCommand(tc.present, tc.command, tc.marker); got != tc.restore {
			t.Errorf("%s: NeedsRestoreCommand(%v, %q, %q) = %v, want %v", tc.name, tc.present, tc.command, tc.marker, got, tc.restore)
		}
	}

	// The uninstall custom action restores exactly the values Windows Installer
	// removes, and the command is the last one it captures.
	values := winurlhandler.HandlerValues("aptv")
	if len(values) != 4 {
		t.Fatalf("HandlerValues(aptv) has %d values, want 4", len(values))
	}
	if values[0].Key != `Software\Classes\aptv` || values[0].Name != "" ||
		values[1].Key != `Software\Classes\aptv` || values[1].Name != "URL Protocol" ||
		values[2].Key != `Software\Classes\aptv\DefaultIcon` || values[2].Name != "" ||
		values[3].Key != `Software\Classes\aptv\shell\open\command` || values[3].Name != "" {
		t.Errorf("unexpected handler values: %+v", values)
	}
	if marker := winurlhandler.MarkerKey("aptv"); marker != `Software\binggantv\UrlProtocols\aptv` {
		t.Errorf("MarkerKey(aptv) = %q", marker)
	}
}

func TestWindowsPackagingAuditSharedSchemeAndBuildIsolation(t *testing.T) {
	scriptBytes := wave15Read(t, "scripts/package_windows.ps1")
	if !bytes.HasPrefix(scriptBytes, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("scripts/package_windows.ps1 must keep its UTF-8 BOM")
	}
	script := string(scriptBytes)

	// Shared URL schemes must only register when unowned or already owned by the
	// exact command this package writes; uninstall must capture and restore a
	// foreign handler instead of letting Windows Installer delete it.
	for _, fragment := range []string{
		"$ownedUrlSchemes = @('binggantv', 'kankan')",
		`EXISTING_PROTOCOL_`,
		`OWN_PROTOCOL_`,
		`LEGACY_PROTOCOL_`,
		`WIX_UPGRADE_DETECTED AND NOT $ownProp`,
		`$legacyCommand = '&quot;[LocalAppDataFolder]Programs\binggantv\binggantv.exe&quot; &quot;%1&quot;'`,
		`<CustomAction Id="SetLegacyProtocol_$schemeId" Property="$legacyProp" Value="$legacyCommand" Execute="immediate" />`,
		"<Custom Action=`\"SetLegacyProtocol_$schemeId`\" Before=`\"CostFinalize`\" Condition=`\"WIX_UPGRADE_DETECTED`\" />",
		`SearchOwnProtocol_$schemeId`,
		`Software\binggantv\UrlProtocols\$scheme`,
		`$urlSchemeTransaction = '[ProductCode]'`,
		`--transaction $urlSchemeTransaction`,
		`CaptureUrlSchemeState_$schemeId`,
		`RestoreUrlSchemeState_$schemeId`,
		`CaptureUrlSchemeUpgrade_$schemeId`,
		`RestoreUrlSchemeUpgrade_$schemeId`,
		`RollbackUrlSchemeState_$schemeId`,
		`Execute="rollback"`,
		`Schedule="afterInstallInitialize"`,
		`Before="RemoveRegistryValues"`,
		`After="RemoveRegistryValues"`,
		`Before="RemoveExistingProducts"`,
		`After="InstallFinalize"`,
		"Before=`\"CostFinalize`\"",
		`Condition="REMOVE~=&quot;ALL&quot;"`,
		`Condition="WIX_UPGRADE_DETECTED AND NOT REMOVE~=&quot;ALL&quot;"`,
		`winurlhandler\cmd\winurlhandler`,
		`__URL_HANDLER_BINARY__`,
		`__URL_SCHEME_SEQUENCE__`,
	} {
		if !strings.Contains(script, fragment) {
			t.Errorf("scripts/package_windows.ps1 missing shared-scheme ownership fragment %q", fragment)
		}
	}
	// The legacy-command property must be a formatted runtime custom action:
	// a literal Property value cannot expand [LocalAppDataFolder].
	if strings.Contains(script, `<Property Id="$legacyProp" Secure="yes"`) {
		t.Error("LEGACY_PROTOCOL_* must not be authored as a literal Property table value")
	}
	// A failed run must not delete another packager's published artifacts
	// before it has built its own, and the publication must stage checksums
	// privately and swap the complete set with rollback.
	for _, fragment := range []string{
		`$publishBackupDir = Join-Path $WorkDir 'publish-backup'`,
		`$publishSet = [ordered]@{ $ZipPath = $zipTemp; "$ZipPath.sha256" = "$zipTemp.sha256" }`,
		`$knownPaths = @($ZipPath, "$ZipPath.sha256", $MsiPath, "$MsiPath.sha256", $WixPdbPath)`,
		`[System.IO.File]::Move($path, $backup)`,
		`Write-Sha256 $zipTemp`,
		`$keepWorkDir = $true`,
	} {
		if !strings.Contains(script, fragment) {
			t.Errorf("scripts/package_windows.ps1 missing publication fragment %q", fragment)
		}
	}
	if strings.Contains(script, "An invalid or missing payload must not leave a previous release") {
		t.Error("the packager must not delete public artifacts before building")
	}
	// The lock timeout must not advise deleting the kernel lock file.
	if strings.Contains(script, "remove it if an earlier packaging run was interrupted") ||
		!strings.Contains(script, "do not delete $lock") {
		t.Error("the Windows resource lock timeout must tell users not to delete the lock file")
	}

	// Parallel `make -j build-all package-windows` must not race on
	// build/windows-amd64/binggantv.exe or on the root resource object.
	makefile := string(wave15Read(t, "Makefile"))
	if !strings.Contains(makefile, "CROSS_BUILD_DIR := $(BUILD_DIR)/cross") ||
		!strings.Contains(makefile, "$(CROSS_BUILD_DIR)/windows-amd64/binggantv.exe") ||
		strings.Contains(makefile, "$(BUILD_DIR)/windows-amd64/binggantv.exe") {
		t.Errorf("Makefile build-all must write cross-builds to a distinct CROSS_BUILD_DIR")
	}
	// The lock must be a fixed repo-root path that both the packager and every
	// make invocation share regardless of BUILD_DIR, and must be a kernel file
	// lock so a crashed run cannot leave a stale lock or delete a fresh one.
	if !strings.Contains(makefile, "WINDOWS_RESOURCE_LOCK := $(CURDIR)/build/windows-resource.lock") ||
		!strings.Contains(makefile, `WINDOWS_RESOURCE_LOCK="$(WINDOWS_RESOURCE_LOCK)" ./scripts/with_windows_resource_lock.sh`) {
		t.Errorf("Makefile build-all must take the packager's fixed repo-root windows-resource lock")
	}
	lockHelper := string(wave15Read(t, "scripts/with_windows_resource_lock.sh"))
	for _, fragment := range []string{
		`WINDOWS_RESOURCE_LOCK:-$ROOT/build/windows-resource.lock`,
		`exec 9>"$lock"`,
		`flock -w "$timeout_seconds" 9`,
		`fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)`,
		`os.execvp(command[0], command)`,
		`use Fcntl qw(:flock :DEFAULT);`,
		`flock($handle, LOCK_EX | LOCK_NB)`,
		`timed out waiting for %s`,
	} {
		if !strings.Contains(lockHelper, fragment) {
			t.Errorf("scripts/with_windows_resource_lock.sh missing kernel-lock fragment %q", fragment)
		}
	}
	// No age-based directory recovery: it can remove a lock another process
	// has just acquired.
	for _, fragment := range []string{`mkdir "$lock"`, `-mmin`, `rmdir "$lock"`} {
		if strings.Contains(lockHelper, fragment) {
			t.Errorf("scripts/with_windows_resource_lock.sh must not use directory/age-based locking %q", fragment)
		}
	}
	for _, fragment := range []string{
		`$WorkDir = Join-Path $BuildDir "work-$([guid]::NewGuid().ToString('N'))"`,
		`$StageDir = Join-Path $WorkDir 'stage'`,
		`$IconDir = Join-Path $WorkDir 'icons'`,
		`$WixDir = Join-Path $WorkDir 'wix'`,
		`$WixObjDir = Join-Path $WorkDir 'wix-obj'`,
		`'-intermediateFolder', $WixObjDir`,
		`$buildExeTemp = Join-Path $WorkDir 'binggantv.exe'`,
		`$zipTemp = Join-Path $WorkDir`,
		`$msiTemp = Join-Path $WorkDir`,
		`Invoke-GoWithArguments (New-GoBuildCommandLine $buildExeTemp)`,
		`[System.IO.File]::Copy($buildExeTemp, (Join-Path $StageDir 'binggantv.exe'), $true)`,
		`Enter-WindowsResourceLock`,
		`Exit-WindowsResourceLock $resourceLock`,
		`windows-resource.lock`,
		`[System.IO.Directory]::Delete($WorkDir, $true)`,
		// The lock is an OS file lock that only retries sharing violations;
		// a parameter or permission error must surface immediately instead of
		// being swallowed by a catch-all.
		`[System.IO.File]::Open(`,
		`[System.IO.FileMode]::OpenOrCreate`,
		`[System.IO.FileShare]::None`,
		`catch [System.IO.IOException]`,
	} {
		if !strings.Contains(script, fragment) {
			t.Errorf("scripts/package_windows.ps1 missing isolated staging fragment %q", fragment)
		}
	}
	if strings.Contains(script, "New-Item -LiteralPath") {
		t.Error("scripts/package_windows.ps1 must not lock with an invalid New-Item -LiteralPath call")
	}

	// On hosts with PowerShell, render the WiX manifest for the real manifest
	// schemes and verify exact handler ownership, upgrade migration and
	// uninstall preservation.
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		return
	}
	wxs := windowsPackagingRenderWix(t, shell, `{"name":"Test TV","version":"1.2.3","identifier":"com.example.test","urlSchemes":["aptv","binggantv","kankan"],"fileAssociations":[]}`)
	var doc struct {
		Package struct {
			Properties []struct {
				ID     string `xml:"Id,attr"`
				Value  string `xml:"Value,attr"`
				Secure string `xml:"Secure,attr"`
				Search *struct {
					ID   string `xml:"Id,attr"`
					Root string `xml:"Root,attr"`
					Key  string `xml:"Key,attr"`
					Type string `xml:"Type,attr"`
				} `xml:"RegistrySearch"`
			} `xml:"Property"`
			Binaries []struct {
				ID         string `xml:"Id,attr"`
				SourceFile string `xml:"SourceFile,attr"`
			} `xml:"Binary"`
			Actions []struct {
				ID          string `xml:"Id,attr"`
				BinaryRef   string `xml:"BinaryRef,attr"`
				ExeCommand  string `xml:"ExeCommand,attr"`
				Property    string `xml:"Property,attr"`
				Value       string `xml:"Value,attr"`
				Execute     string `xml:"Execute,attr"`
				Impersonate string `xml:"Impersonate,attr"`
				Return      string `xml:"Return,attr"`
			} `xml:"CustomAction"`
			MajorUpgrade []struct {
				Schedule string `xml:"Schedule,attr"`
			} `xml:"MajorUpgrade"`
			Sequence struct {
				Customs []struct {
					Action    string `xml:"Action,attr"`
					Before    string `xml:"Before,attr"`
					After     string `xml:"After,attr"`
					Condition string `xml:"Condition,attr"`
					Text      string `xml:",chardata"`
				} `xml:"Custom"`
			} `xml:"InstallExecuteSequence"`
		} `xml:"Package"`
		Groups []struct {
			ID         string `xml:"Id,attr"`
			Components []struct {
				ID        string `xml:"Id,attr"`
				Condition string `xml:"Condition,attr"`
				Keys      []struct {
					Key    string `xml:"Key,attr"`
					Values []struct {
						Value   string `xml:"Value,attr"`
						KeyPath string `xml:"KeyPath,attr"`
					} `xml:"RegistryValue"`
				} `xml:"RegistryKey"`
			} `xml:"Component"`
		} `xml:"Fragment>ComponentGroup"`
	}
	if err := xml.Unmarshal(wxs, &doc); err != nil {
		t.Fatal(err)
	}

	searches := make(map[string]struct{ root, key, typ string })
	for _, prop := range doc.Package.Properties {
		if prop.Search != nil {
			searches[prop.ID] = struct{ root, key, typ string }{prop.Search.Root, prop.Search.Key, prop.Search.Type}
		}
	}
	if search, ok := searches["EXISTING_PROTOCOL_APTV"]; !ok {
		t.Error("missing HKCR ownership search for shared scheme aptv")
	} else if search.root != "HKCR" || search.key != `aptv\shell\open\command` || search.typ != "raw" {
		t.Errorf("unexpected EXISTING_PROTOCOL_APTV search: %+v", search)
	}
	if search, ok := searches["OWN_PROTOCOL_APTV"]; !ok {
		t.Error("missing HKCU marker search for shared scheme aptv")
	} else if search.root != "HKCU" || search.key != `Software\binggantv\UrlProtocols\aptv` || search.typ != "raw" {
		t.Errorf("unexpected OWN_PROTOCOL_APTV search: %+v", search)
	}
	for _, id := range []string{"EXISTING_PROTOCOL_BINGGANTV", "EXISTING_PROTOCOL_KANKAN", "OWN_PROTOCOL_BINGGANTV", "OWN_PROTOCOL_KANKAN"} {
		if _, ok := searches[id]; ok {
			t.Errorf("app-owned scheme should not have an ownership search: %s", id)
		}
	}

	// A pre-ownership-marker release installed exactly the legacy command, so
	// WIX_UPGRADE_DETECTED may take over the handler only when the live value
	// equals this property. Anything else is foreign and must be preserved.
	// [LocalAppDataFolder] only expands at install time, so the value must be
	// formatted by a Type 51 custom action, never stored literally in the
	// Property table (where it would stay unexpanded).
	var legacySet *struct{ property, value, execute string }
	for _, action := range doc.Package.Actions {
		if action.ID == "SetLegacyProtocol_aptv" {
			legacySet = &struct{ property, value, execute string }{action.Property, action.Value, action.Execute}
		}
	}
	if legacySet == nil {
		t.Error("missing SetLegacyProtocol_aptv custom action")
	} else if legacySet.property != "LEGACY_PROTOCOL_APTV" ||
		legacySet.value != `"[LocalAppDataFolder]Programs\binggantv\binggantv.exe" "%1"` ||
		legacySet.execute != "immediate" {
		t.Errorf("unexpected LEGACY_PROTOCOL_APTV custom action: %+v", legacySet)
	}
	for _, prop := range doc.Package.Properties {
		if prop.ID == "LEGACY_PROTOCOL_APTV" {
			t.Errorf("LEGACY_PROTOCOL_APTV must not be a literal Property table value: %q", prop.Value)
		}
	}
	if len(doc.Package.MajorUpgrade) != 1 || doc.Package.MajorUpgrade[0].Schedule != "afterInstallInitialize" {
		t.Errorf("upgrade must schedule RemoveExistingProducts afterInstallInitialize so rollback covers it: %+v", doc.Package.MajorUpgrade)
	}

	conditions := make(map[string]string)
	components := make(map[string]struct {
		condition string
		keys      []struct {
			key    string
			values []struct{ value, keyPath string }
		}
	})
	for _, group := range doc.Groups {
		for _, component := range group.Components {
			conditions[component.ID] = component.Condition
			entry := struct {
				condition string
				keys      []struct {
					key    string
					values []struct{ value, keyPath string }
				}
			}{condition: component.Condition}
			for _, key := range component.Keys {
				keyEntry := struct {
					key    string
					values []struct{ value, keyPath string }
				}{key: key.Key}
				for _, value := range key.Values {
					keyEntry.values = append(keyEntry.values, struct{ value, keyPath string }{value.Value, value.KeyPath})
				}
				entry.keys = append(entry.keys, keyEntry)
			}
			components[component.ID] = entry
		}
	}

	wantCond := "NOT EXISTING_PROTOCOL_APTV OR (OWN_PROTOCOL_APTV AND EXISTING_PROTOCOL_APTV ~= OWN_PROTOCOL_APTV) OR (WIX_UPGRADE_DETECTED AND NOT OWN_PROTOCOL_APTV AND EXISTING_PROTOCOL_APTV ~= LEGACY_PROTOCOL_APTV)"
	cond, ok := conditions["UrlProtocol_aptv"]
	if !ok {
		t.Fatal("missing shared scheme component UrlProtocol_aptv")
	}
	if cond != wantCond {
		t.Errorf("shared scheme condition = %q, want %q", cond, wantCond)
	}
	if strings.Contains(cond, "~><") || strings.Contains(cond, "binggantv.exe") {
		t.Errorf("shared scheme ownership must be an exact command comparison, got %q", cond)
	}
	for _, id := range []string{"UrlProtocol_binggantv", "UrlProtocol_kankan"} {
		cond, ok := conditions[id]
		if !ok {
			t.Errorf("missing app-owned scheme component %s", id)
			continue
		}
		if cond != "" {
			t.Errorf("app-owned scheme %s must install unconditionally, got %q", id, cond)
		}
	}

	marker, ok := components["UrlSchemeState_aptv"]
	if !ok {
		t.Fatal("missing aptv ownership marker component")
	}
	if marker.condition != wantCond {
		t.Errorf("marker condition = %q, want %q", marker.condition, wantCond)
	}
	if len(marker.keys) != 1 || marker.keys[0].key != `Software\binggantv\UrlProtocols\aptv` ||
		len(marker.keys[0].values) != 1 || marker.keys[0].values[0].value != `"[INSTALLFOLDER]binggantv.exe" "%1"` ||
		marker.keys[0].values[0].keyPath != "yes" {
		t.Errorf("unexpected aptv ownership marker: %+v", marker)
	}

	if len(doc.Package.Binaries) != 1 || doc.Package.Binaries[0].ID != "UrlSchemeHandler" ||
		!strings.HasSuffix(doc.Package.Binaries[0].SourceFile, "winurlhandler.exe") {
		t.Errorf("missing URL scheme handler binary: %+v", doc.Package.Binaries)
	}
	actions := make(map[string]struct{ binaryRef, command, execute, impersonate, result string })
	handlerActions := 0
	for _, action := range doc.Package.Actions {
		actions[action.ID] = struct{ binaryRef, command, execute, impersonate, result string }{
			action.BinaryRef, action.ExeCommand, action.Execute, action.Impersonate, action.Return,
		}
		if action.BinaryRef == "UrlSchemeHandler" {
			handlerActions++
		}
	}
	if handlerActions != 5 {
		t.Errorf("expected 5 URL scheme custom actions (uninstall + upgrade + rollback for aptv), got %d: %+v", handlerActions, doc.Package.Actions)
	}
	for _, tc := range []struct {
		id, command, execute, impersonate string
	}{
		{"CaptureUrlSchemeState_aptv", "--capture --scheme aptv", "deferred", "yes"},
		{"RestoreUrlSchemeState_aptv", "--restore --scheme aptv", "deferred", "yes"},
		{"CaptureUrlSchemeUpgrade_aptv", "--capture --scheme aptv", "immediate", ""},
		{"RestoreUrlSchemeUpgrade_aptv", "--restore --scheme aptv", "immediate", ""},
	} {
		action, ok := actions[tc.id]
		if !ok {
			t.Errorf("missing custom action %s", tc.id)
			continue
		}
		wantCommand := regexp.MustCompile(`^` + regexp.QuoteMeta(tc.command) + ` --transaction \[ProductCode\]$`)
		if action.binaryRef != "UrlSchemeHandler" || !wantCommand.MatchString(action.command) ||
			action.execute != tc.execute || action.impersonate != tc.impersonate || action.result != "check" {
			t.Errorf("unexpected custom action %s: %+v", tc.id, action)
		}
	}
	// ICE63: with RemoveExistingProducts scheduled after InstallInitialize,
	// every deferred or rollback custom action (which generates a script entry)
	// must be sequenced after it. The rollback restore runs after the old
	// product is removed and before the registry writes it reverses.
	if rollback, ok := actions["RollbackUrlSchemeState_aptv"]; !ok {
		t.Error("missing rollback restore custom action")
	} else if rollback.binaryRef != "UrlSchemeHandler" ||
		rollback.command != "--restore --scheme aptv --transaction [ProductCode]" ||
		rollback.execute != "rollback" || rollback.impersonate != "yes" || rollback.result != "ignore" {
		t.Errorf("unexpected rollback restore action: %+v", rollback)
	}
	// Capture and restore exchange state through the same transaction-scoped
	// identifier, resolved from [ProductCode] at install time so every upgrade
	// run has its own state directory entry instead of one baked at build time.
	transactionOf := func(id string) string {
		command := actions[id].command
		if i := strings.LastIndex(command, "--transaction "); i >= 0 {
			return command[i+len("--transaction "):]
		}
		return ""
	}
	transaction := transactionOf("CaptureUrlSchemeState_aptv")
	if transaction != "[ProductCode]" {
		t.Errorf("capture transaction = %q, want the runtime-resolved [ProductCode]", transaction)
	}
	for _, id := range []string{
		"RestoreUrlSchemeState_aptv", "CaptureUrlSchemeUpgrade_aptv",
		"RestoreUrlSchemeUpgrade_aptv", "RollbackUrlSchemeState_aptv",
	} {
		if got := transactionOf(id); got != transaction {
			t.Errorf("%s uses transaction %q, want the capture transaction %q", id, got, transaction)
		}
	}

	sequence := make(map[string]struct{ before, after, condition string })
	for _, custom := range doc.Package.Sequence.Customs {
		// WiX v4 rejects inner text on <Custom>; the condition must be an
		// attribute so 4.0.6 parses the manifest.
		if custom.Condition == "" {
			t.Errorf("<Custom Action=%q> must carry a Condition attribute", custom.Action)
		}
		if strings.TrimSpace(custom.Text) != "" {
			t.Errorf("<Custom Action=%q> must not carry inner condition text %q", custom.Action, custom.Text)
		}
		sequence[custom.Action] = struct{ before, after, condition string }{custom.Before, custom.After, custom.Condition}
	}
	const (
		uninstallCondition = `REMOVE~="ALL"`
		upgradeCondition   = `WIX_UPGRADE_DETECTED AND NOT REMOVE~="ALL"`
	)
	for _, tc := range []struct{ id, before, after, condition string }{
		{"SetLegacyProtocol_aptv", "CostFinalize", "", "WIX_UPGRADE_DETECTED"},
		{"CaptureUrlSchemeState_aptv", "RemoveRegistryValues", "", uninstallCondition},
		{"RestoreUrlSchemeState_aptv", "", "RemoveRegistryValues", uninstallCondition},
		{"CaptureUrlSchemeUpgrade_aptv", "RemoveExistingProducts", "", upgradeCondition},
		{"RestoreUrlSchemeUpgrade_aptv", "", "InstallFinalize", upgradeCondition},
		{"RollbackUrlSchemeState_aptv", "WriteRegistryValues", "", upgradeCondition},
	} {
		entry, ok := sequence[tc.id]
		if !ok {
			t.Errorf("missing sequence entry %s", tc.id)
			continue
		}
		if entry.before != tc.before || entry.after != tc.after || entry.condition != tc.condition {
			t.Errorf("unexpected sequence entry %s: %+v", tc.id, entry)
		}
	}
}

// windowsPackagingRenderWix runs the packager's manifest and WiX authoring
// section without WiX or a Windows host and returns the rendered .wxs.
func windowsPackagingRenderWix(t *testing.T, shell, manifest string) []byte {
	t.Helper()
	scriptBytes := wave15Read(t, "scripts/package_windows.ps1")
	if !bytes.HasPrefix(scriptBytes, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("scripts/package_windows.ps1 must keep its UTF-8 BOM")
	}
	source := string(scriptBytes[3:])
	_, metadata, ok := strings.Cut(source, "# --- Manifest ")
	if !ok {
		t.Fatal("missing Manifest section")
	}
	metadata = metadata[strings.IndexByte(metadata, '\n')+1:]
	metadata, _, ok = strings.Cut(metadata, "# The build tags mirror")
	if !ok {
		t.Fatal("missing build flags separator")
	}
	_, wixSrc, ok := strings.Cut(source, "# --- WiX manifest ")
	if !ok {
		t.Fatal("missing WiX section")
	}
	wixSrc = wixSrc[strings.IndexByte(wixSrc, '\n')+1:]
	wixSrc, _, ok = strings.Cut(wixSrc, "# --- MSI ")
	if !ok {
		t.Fatal("missing MSI separator")
	}
	dir := t.TempDir()
	wave15Write(t, filepath.Join(dir, "mygo.json"), []byte(manifest), 0600)
	prelude := `
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$Root = $PSScriptRoot
$WixDir = Join-Path $Root 'wix'
$WxsPath = Join-Path $WixDir 'fixture.wxs'
$BuildDir = Join-Path $Root 'build'
$UrlHandlerExe = Join-Path $BuildDir 'winurlhandler.exe'
$Version = ''
$MsiVersion = '1.2.3'
$hasFFmpeg = $hasFFprobe = $hasLibmpv = $false
$vulkanDll = $null
function Write-Step([string]$Message) {}
`
	render := filepath.Join(dir, "render.ps1")
	wave15Write(t, render, append([]byte{0xef, 0xbb, 0xbf}, []byte(prelude+metadata+wixSrc)...), 0600)
	if out, err := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", render).CombinedOutput(); err != nil {
		t.Fatalf("render WiX: %v\n%s", err, out)
	}
	return wave15Read(t, filepath.Join(dir, "wix", "fixture.wxs"))
}

func TestWindowsPackagingAuditWixIdentifierLimit(t *testing.T) {
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable")
	}
	// Every generated identifier must fit WiX's 72-character limit. A 48-char
	// escaped id still fits exactly beside the 24-char longest action prefix;
	// 49 and above must be hashed down. The previously overflowing 49- and
	// 50-char cases are covered, as is punctuation whose escaped id crosses
	// the limit while the raw scheme length does not.
	for _, tc := range []struct {
		name   string
		scheme string
		hashed bool
	}{
		{"plain-48", strings.Repeat("a", 48), false},
		{"plain-49", strings.Repeat("a", 49), true},
		{"plain-50", strings.Repeat("a", 50), true},
		{"plain-64", strings.Repeat("a", 64), true},
		{"escaped-plus-73", "a" + strings.Repeat("+", 24), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := fmt.Sprintf(`{"name":"Test TV","version":"1.2.3","identifier":"com.example.test","urlSchemes":[%q],"fileAssociations":[]}`, tc.scheme)
			wxs := windowsPackagingRenderWix(t, shell, manifest)
			identifiers := regexp.MustCompile(`(?:Id|Action)="([^"]*)"`)
			for _, match := range identifiers.FindAllSubmatch(wxs, -1) {
				if len(match[1]) > 72 {
					t.Errorf("WiX identifier %q is %d characters, over the 72-character limit", match[1], len(match[1]))
				}
			}
			if got := bytes.Contains(wxs, []byte("hash_")); got != tc.hashed {
				t.Errorf("hashed identifier = %v, want %v for scheme %q", got, tc.hashed, tc.scheme)
			}
		})
	}
}

func TestWindowsPackagingAuditMakeCleanKeepsResourceLock(t *testing.T) {
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make unavailable")
	}
	for _, tc := range []struct {
		name string
		args []string
		dir  string
	}{
		{"default", []string{"-n", "clean"}, `sh "build"`},
		{"custom", []string{"-n", "BUILD_DIR=custom dir", "clean"}, `sh "custom dir"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(makeBin, tc.args...).CombinedOutput()
			if err != nil {
				t.Fatalf("make -n: %v\n%s", err, out)
			}
			recipe := string(out)
			// The cleanup runs under the same kernel lock as the packager and
			// skips only the configured lock inode, so unlinking it cannot admit
			// a concurrent Windows resource build while the cleanup is still
			// running. A file that merely shares the name in another BUILD_DIR is
			// not the lock and must be removed normally.
			if !strings.Contains(recipe, "with_windows_resource_lock.sh") ||
				!strings.Contains(recipe, tc.dir) ||
				!strings.Contains(recipe, `"$entry" -ef "$lock_path"`) {
				t.Errorf("make clean must preserve the configured Windows resource lock and clean %s:\n%s", tc.dir, recipe)
			}
			if strings.Contains(recipe, `rm -rf "build"`) {
				t.Errorf("make clean must not remove the build directory wholesale:\n%s", recipe)
			}
		})
	}
}

// make clean expands BUILD_DIR into a shell glob, so an empty or root-like
// value turns `"$1"/*` into `/*`. The recipe must refuse those values (and
// paths with a ".." component) before running any rm, and still clean a normal
// build directory. The recipe runs in a disposable copy of the Makefile with a
// stub rm first in PATH, so a regression can be observed but never deletes
// anything.
func TestWindowsPackagingAuditMakeCleanRefusesUnsafeBuildDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the clean recipe requires a POSIX shell")
	}
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make unavailable")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	haveLocker := false
	for _, tool := range []string{"flock", "python3", "perl"} {
		if _, err := exec.LookPath(tool); err == nil {
			haveLocker = true
		}
	}
	if !haveLocker {
		t.Skip("with_windows_resource_lock.sh needs flock, python3, or perl")
	}

	newFixtureAt := func(t *testing.T, dir string) (path string) {
		t.Helper()
		makefile, err := os.ReadFile("Makefile")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0600); err != nil {
			t.Fatal(err)
		}
		lockScript, err := os.ReadFile(filepath.Join("scripts", "with_windows_resource_lock.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scripts", "with_windows_resource_lock.sh"), lockScript, 0700); err != nil {
			t.Fatal(err)
		}
		stubDir := filepath.Join(dir, "stub-bin")
		if err := os.MkdirAll(stubDir, 0700); err != nil {
			t.Fatal(err)
		}
		stubLog := filepath.Join(dir, "rm.log")
		stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + stubLog + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(stubDir, "rm"), []byte(stub), 0700); err != nil {
			t.Fatal(err)
		}
		return stubDir + string(os.PathListSeparator) + os.Getenv("PATH")
	}
	newFixture := func(t *testing.T) (dir, path string) {
		t.Helper()
		dir = t.TempDir()
		return dir, newFixtureAt(t, dir)
	}
	runMake := func(t *testing.T, dir, path string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(makeBin, append([]string{"clean"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+path)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	for _, tc := range []struct{ name, buildDir string }{
		{"empty", ""},
		{"dot", "."},
		{"dotdot", ".."},
		{"root", "/"},
		{"double-slash", "//"},
		{"dot-slash", "./"},
		{"leading-dotdot", "../escape"},
		{"embedded-dotdot", "build/../escape"},
	} {
		t.Run("unsafe-"+tc.name, func(t *testing.T) {
			dir, path := newFixture(t)
			stubLog := filepath.Join(dir, "rm.log")
			out, err := runMake(t, dir, path, "BUILD_DIR="+tc.buildDir)
			if err == nil {
				t.Fatalf("make clean BUILD_DIR=%q must refuse:\n%s", tc.buildDir, out)
			}
			if !strings.Contains(out, "refusing to clean unsafe BUILD_DIR=") {
				t.Errorf("refusal should name the unsafe BUILD_DIR:\n%s", out)
			}
			if log, readErr := os.ReadFile(stubLog); readErr == nil && len(bytes.TrimSpace(log)) != 0 {
				t.Errorf("an unsafe BUILD_DIR reached rm: %s", log)
			}
		})
	}

	// A symlink alias of the checkout root or one of its ancestors is just as
	// dangerous as the raw path: the recipe must resolve BUILD_DIR physically
	// before it decides. BUILD_DIR=./ above is the checked-in spelling of the
	// same bug; these links cover the aliased spellings.
	for _, tc := range []struct{ name, target string }{
		{"symlink-to-checkout-root", "checkout"},
		{"symlink-to-parent", "parent"},
	} {
		t.Run("unsafe-"+tc.name, func(t *testing.T) {
			dir, path := newFixture(t)
			target := dir
			if tc.target == "parent" {
				target = filepath.Dir(dir)
			}
			if err := os.Symlink(target, filepath.Join(dir, "buildlink")); err != nil {
				t.Skipf("cannot create a directory symlink: %v", err)
			}
			stubLog := filepath.Join(dir, "rm.log")
			out, err := runMake(t, dir, path, "BUILD_DIR=buildlink")
			if err == nil {
				t.Fatalf("make clean through a symlink to %s must refuse:\n%s", target, out)
			}
			if !strings.Contains(out, "refusing to clean unsafe BUILD_DIR=") {
				t.Errorf("refusal should name the unsafe BUILD_DIR:\n%s", out)
			}
			if log, readErr := os.ReadFile(stubLog); readErr == nil && len(bytes.TrimSpace(log)) != 0 {
				t.Errorf("a symlinked unsafe BUILD_DIR reached rm: %s", log)
			}
		})
	}

	// A symlink anywhere in BUILD_DIR's parent chain is refused as well: the
	// old recipe resolved it physically and deleted the link target's contents,
	// even when the link pointed outside the checkout.
	t.Run("unsafe-symlink-parent-component", func(t *testing.T) {
		dir, path := newFixture(t)
		realDir := filepath.Join(dir, "realbuild")
		if err := os.MkdirAll(filepath.Join(realDir, "nested"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realDir, "nested", "keep"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDir, filepath.Join(dir, "buildlink")); err != nil {
			t.Skipf("cannot create a directory symlink: %v", err)
		}
		stubLog := filepath.Join(dir, "rm.log")
		out, err := runMake(t, dir, path, "BUILD_DIR=buildlink/nested")
		if err == nil {
			t.Fatalf("make clean through a symlinked parent directory must refuse:\n%s", out)
		}
		if !strings.Contains(out, "refusing to clean unsafe BUILD_DIR=") {
			t.Errorf("refusal should name the unsafe BUILD_DIR:\n%s", out)
		}
		if log, readErr := os.ReadFile(stubLog); readErr == nil && len(bytes.TrimSpace(log)) != 0 {
			t.Errorf("a symlinked BUILD_DIR reached rm: %s", log)
		}
		if content, readErr := os.ReadFile(filepath.Join(realDir, "nested", "keep")); readErr != nil || string(content) != "keep" {
			t.Errorf("make clean reached through the symlink: %v", readErr)
		}
	})

	// On a case-insensitive filesystem a differently-cased spelling of the
	// checkout root is the same directory; a string comparison alone misses it,
	// so the recipe also compares device and inode with the root and every one
	// of its ancestors.
	t.Run("unsafe-case-insensitive-checkout-alias", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(base, "CaseCheckout")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := newFixtureAt(t, dir)
		alias := filepath.Join(base, "casecheckout")
		if _, statErr := os.Stat(alias); statErr != nil {
			t.Skip("this filesystem is case-sensitive")
		}
		build := filepath.Join(dir, "build")
		if err := os.MkdirAll(filepath.Join(build, "obj"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(build, "obj", "keep"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		stubLog := filepath.Join(dir, "rm.log")
		out, err := runMake(t, dir, path, "BUILD_DIR="+alias)
		if err == nil {
			t.Fatalf("make clean with a case-aliased checkout root must refuse:\n%s", out)
		}
		if !strings.Contains(out, "refusing to clean unsafe BUILD_DIR=") {
			t.Errorf("refusal should name the unsafe BUILD_DIR:\n%s", out)
		}
		if log, readErr := os.ReadFile(stubLog); readErr == nil && len(bytes.TrimSpace(log)) != 0 {
			t.Errorf("a case-aliased checkout root reached rm: %s", log)
		}
		if content, readErr := os.ReadFile(filepath.Join(build, "obj", "keep")); readErr != nil || string(content) != "keep" {
			t.Errorf("make clean deleted the checkout through a case alias: %v", readErr)
		}
	})

	t.Run("default-cleans-build-and-keeps-lock", func(t *testing.T) {
		dir, _ := newFixture(t)
		build := filepath.Join(dir, "build")
		if err := os.MkdirAll(filepath.Join(build, "windows-amd64"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(build, "..cache"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(build, "..cache", "entry"), []byte("cached"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(build, "windows-amd64", "rsrc_windows_amd64.syso"), []byte("object"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(build, "windows-resource.lock"), []byte("lock"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "dist"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "dist", "binggantv.zip"), []byte("artifact"), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := runMake(t, dir, os.Getenv("PATH"))
		if err != nil {
			t.Fatalf("make clean: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(build, "windows-amd64")); !os.IsNotExist(err) {
			t.Errorf("make clean must remove the contents of build: %v", err)
		}
		if _, err := os.Stat(filepath.Join(build, "..cache")); !os.IsNotExist(err) {
			t.Errorf("make clean must remove double-dot entries such as ..cache: %v", err)
		}
		if _, err := os.Stat(filepath.Join(build, "windows-resource.lock")); err != nil {
			t.Errorf("make clean must preserve the Windows resource lock: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "dist")); !os.IsNotExist(err) {
			t.Errorf("make clean must remove dist: %v", err)
		}
	})

	t.Run("missing-build-dir-is-already-clean", func(t *testing.T) {
		dir, _ := newFixture(t)
		out, err := runMake(t, dir, os.Getenv("PATH"), "BUILD_DIR=missing")
		if err != nil {
			t.Fatalf("cleaning a missing BUILD_DIR must succeed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
			t.Errorf("make clean must not create a missing BUILD_DIR: %v", err)
		}
	})
}

// make clean must remove the contents of BUILD_DIR and dist while holding the
// shared Windows resource lock. The fixture stands in a lock helper that marks
// the lock held, and an rm stub that records for every removal whether that
// marker was present.
func TestWindowsPackagingAuditMakeCleanRemovesDistUnderLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the clean recipe requires a POSIX shell")
	}
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make unavailable")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash unavailable")
	}
	dir := t.TempDir()
	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0600); err != nil {
		t.Fatal(err)
	}
	lockMarker := filepath.Join(dir, "lock-held")
	rmLog := filepath.Join(dir, "rm.log")
	scriptsDir := filepath.Join(dir, "scripts")
	if err := os.MkdirAll(scriptsDir, 0700); err != nil {
		t.Fatal(err)
	}
	// The helper must clear the marker with the real rm: the stub below
	// intercepts `rm` from PATH, and a marker left behind would make every
	// later removal look locked.
	lockStub := "#!/bin/sh\n: > '" + lockMarker + "'\n\"$@\"\nstatus=$?\n/bin/rm -f '" + lockMarker + "'\nexit $status\n"
	if err := os.WriteFile(filepath.Join(scriptsDir, "with_windows_resource_lock.sh"), []byte(lockStub), 0700); err != nil {
		t.Fatal(err)
	}
	stubDir := filepath.Join(dir, "stub-bin")
	if err := os.MkdirAll(stubDir, 0700); err != nil {
		t.Fatal(err)
	}
	rmStub := "#!/bin/sh\nif [ -e '" + lockMarker + "' ]; then state=locked; else state=unlocked; fi\n" +
		"printf '%s %s\\n' \"$state\" \"$*\" >> '" + rmLog + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(stubDir, "rm"), []byte(rmStub), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(dir, "build", "windows-amd64", "binggantv.exe"),
		filepath.Join(dir, "dist", "binggantv.zip"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("artifact"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(makeBin, "clean", "BUILD_DIR=build")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make clean: %v\n%s", err, out)
	}
	log, err := os.ReadFile(rmLog)
	if err != nil {
		t.Fatalf("rm stub never ran: %v\n%s", err, out)
	}
	sawDist := false
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "locked ") {
			t.Errorf("make clean ran a removal outside the resource lock: %q", line)
		}
		if strings.Contains(line, "dist") {
			sawDist = true
		}
	}
	if !sawDist {
		t.Errorf("make clean must remove dist inside the resource lock:\n%s", log)
	}
}

// The packager must acquire the shared Windows resource lock once and hold it
// across the whole build, staging, MSI and publication lifecycle. A second
// acquire/release pair around the publish phase leaves a window in which
// `make clean` can delete the staged executables.
func TestWindowsPackagingAuditPackagerHoldsResourceLockAcrossPublish(t *testing.T) {
	script := string(wave15Read(t, "scripts/package_windows.ps1"))
	if got := strings.Count(script, "= Enter-WindowsResourceLock"); got != 1 {
		t.Errorf("scripts/package_windows.ps1 must acquire the resource lock exactly once, found %d", got)
	}
	if strings.Contains(script, "$publishLock") {
		t.Error("the publish phase must reuse the lock held since the build, not take a second lock")
	}
	enter := strings.Index(script, "$resourceLock = Enter-WindowsResourceLock")
	release := strings.Index(script, "Exit-WindowsResourceLock $resourceLock")
	if enter < 0 || release < 0 {
		t.Fatalf("missing single resource lock acquire/release: enter=%d release=%d", enter, release)
	}
	anchors := map[string]int{
		"zip temp":       strings.Index(script, "$zipTemp = Join-Path $WorkDir"),
		"msi temp":       strings.Index(script, "$msiTemp = Join-Path $WorkDir"),
		"publish set":    strings.Index(script, "$publishSet = [ordered]@{"),
		"publish marker": strings.Index(script, "# --- Publish"),
	}
	for name, index := range anchors {
		if index < 0 {
			t.Fatalf("missing %s anchor", name)
		}
		if index < enter {
			t.Errorf("the resource lock must be acquired before the %s (lock at %d, anchor at %d)", name, enter, index)
		}
		if index > release {
			t.Errorf("the resource lock must be released after the %s (lock release at %d, anchor at %d)", name, release, index)
		}
	}
	if strings.Count(script, "Exit-WindowsResourceLock $resourceLock") != 1 {
		t.Error("the resource lock must be released exactly once")
	}
	if strings.Contains(script[enter:release], "Exit-WindowsResourceLock") {
		t.Error("the packager must not release the resource lock before publication finishes")
	}
}

// A concurrent `make clean` may delete dist the moment the packager releases
// the resource lock, so the artifact listing must be captured while the lock is
// still held and printed afterwards from that record. The old code rescanned
// dist after the finally block and failed after it had already printed Done.
func TestWindowsPackagingAuditListsPublishedArtifactsUnderResourceLock(t *testing.T) {
	script := string(wave15Read(t, "scripts/package_windows.ps1"))
	release := strings.Index(script, "Exit-WindowsResourceLock $resourceLock")
	if release < 0 {
		t.Fatal("missing the single resource lock release")
	}
	capture := strings.Index(script, "$publishedListing = @(")
	if capture < 0 {
		t.Fatal("the packager must record the published artifact listing")
	}
	finally := strings.LastIndex(script[:release], "} finally {")
	if finally < 0 {
		t.Fatal("missing the finally block that releases the resource lock")
	}
	if capture > finally {
		t.Error("the published artifact listing must be captured inside the try block before the lock is released")
	}
	done := strings.Index(script, "Write-Step 'Done.'")
	if done < 0 || done < release {
		t.Fatal("missing the Done step after publication")
	}
	tail := script[done:]
	if strings.Contains(tail, "Get-ChildItem") {
		t.Error("the artifact listing must be printed from the recorded set, not rescanned from dist")
	}
	if !strings.Contains(tail, "$publishedListing") {
		t.Error("the Done step must print the recorded artifact listing")
	}
}

// WindowsPackagingAttr returns the value of name="..." on one WiX source line.
func windowsPackagingAttr(line, name string) string {
	_, rest, ok := strings.Cut(line, name+`="`)
	if !ok {
		return ""
	}
	value, _, ok := strings.Cut(rest, `"`)
	if !ok {
		return ""
	}
	return value
}

// ICE63 requires RemoveExistingProducts, when scheduled afterInstallInitialize,
// to precede every script-generating custom action: deferred and rollback
// actions. The upgrade rollback restore must be sequenced after
// RemoveExistingProducts and before the registry/deferred writes it reverses.
func TestWindowsPackagingAuditWixRollbackSatisfiesICE63(t *testing.T) {
	script := string(wave15Read(t, "scripts/package_windows.ps1"))
	if !strings.Contains(script, `Schedule="afterInstallInitialize"`) {
		t.Fatal("MajorUpgrade must stay scheduled afterInstallInitialize")
	}
	_, rest, ok := strings.Cut(script, "$protocolActions += @\"\n")
	if !ok {
		t.Fatal("missing $protocolActions here-string")
	}
	actionSource, _, ok := strings.Cut(rest, "\n\"@")
	if !ok {
		t.Fatal("unterminated $protocolActions here-string")
	}
	_, rest, ok = strings.Cut(script, "$protocolSequence += @\"\n")
	if !ok {
		t.Fatal("missing $protocolSequence here-string")
	}
	sequenceSource, _, ok := strings.Cut(rest, "\n\"@")
	if !ok {
		t.Fatal("unterminated $protocolSequence here-string")
	}

	execute := make(map[string]string)
	for _, line := range strings.Split(actionSource, "\n") {
		id := windowsPackagingAttr(line, "Id")
		if id == "" {
			continue
		}
		execute[id] = windowsPackagingAttr(line, "Execute")
	}
	type sequenceEntry struct{ before, after string }
	entries := make(map[string]sequenceEntry)
	for _, line := range strings.Split(sequenceSource, "\n") {
		action := windowsPackagingAttr(line, "Action")
		if action == "" {
			continue
		}
		entries[action] = sequenceEntry{
			before: windowsPackagingAttr(line, "Before"),
			after:  windowsPackagingAttr(line, "After"),
		}
	}

	rollback, ok := entries["RollbackUrlSchemeState_$schemeId"]
	if !ok {
		t.Fatalf("missing rollback sequence entry; entries: %v", entries)
	}
	if execute["RollbackUrlSchemeState_$schemeId"] != "rollback" {
		t.Errorf("RollbackUrlSchemeState must be a rollback action")
	}
	// A rollback action generates a script entry, so it must come after
	// RemoveExistingProducts; before WriteRegistryValues makes it reverse the
	// registry writes (and the deferred InstallExecute script) it protects.
	if rollback.before == "RemoveExistingProducts" {
		t.Error("ICE63: the rollback action must not be sequenced before RemoveExistingProducts")
	}
	if rollback.before != "WriteRegistryValues" {
		t.Errorf("rollback action Before = %q, want WriteRegistryValues (after RemoveExistingProducts)", rollback.before)
	}
	for action, entry := range entries {
		switch execute[action] {
		case "deferred", "rollback":
			if entry.before == "RemoveExistingProducts" {
				t.Errorf("ICE63: %s is a %s action sequenced before RemoveExistingProducts", action, execute[action])
			}
			if entry.after == "InstallInitialize" {
				t.Errorf("ICE63: %s is a %s action sequenced immediately after InstallInitialize, before RemoveExistingProducts", action, execute[action])
			}
		}
	}
	// The upgrade capture is immediate (no script entry), so it may run before
	// RemoveExistingProducts to preserve a handler the old product is about to
	// remove; the restore runs after the whole install.
	if execute["CaptureUrlSchemeUpgrade_$schemeId"] != "immediate" {
		t.Errorf("CaptureUrlSchemeUpgrade must be immediate so ICE63 does not apply to it")
	}
	if entry := entries["CaptureUrlSchemeUpgrade_$schemeId"]; entry.before != "RemoveExistingProducts" {
		t.Errorf("CaptureUrlSchemeUpgrade Before = %q, want RemoveExistingProducts", entry.before)
	}
	if entry := entries["RestoreUrlSchemeUpgrade_$schemeId"]; entry.after != "InstallFinalize" {
		t.Errorf("RestoreUrlSchemeUpgrade After = %q, want InstallFinalize", entry.after)
	}
}

// The winurlhandler helper is embedded in the .msi, so it must be stripped
// like the app binary instead of shipping the linker's symbol tables.
func TestWindowsPackagingAuditUrlHandlerIsStripped(t *testing.T) {
	script := string(wave15Read(t, "scripts/package_windows.ps1"))
	var buildLine string
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "build -trimpath") && strings.Contains(line, "winurlhandler/cmd/winurlhandler") {
			buildLine = line
		}
	}
	if buildLine == "" {
		t.Fatal("scripts/package_windows.ps1 does not build the winurlhandler helper")
	}
	if !strings.Contains(buildLine, `-ldflags "-s -w"`) {
		t.Errorf("the MSI-embedded winurlhandler helper must be built with -ldflags \"-s -w\":\n%s", buildLine)
	}
}
