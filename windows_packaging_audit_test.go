package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
			DPI      string `xml:"http://schemas.microsoft.com/SMI/2016/WindowsSettings dpiAwareness"`
			CodePage string `xml:"http://schemas.microsoft.com/SMI/2019/WindowsSettings activeCodePage"`
		} `xml:"application>windowsSettings"`
	}
	if err := xml.Unmarshal(res[24][1], &manifest); err != nil {
		t.Fatal(err)
	}
	controls := manifest.Controls
	if manifest.Identity.Name != "test.tv" || manifest.Identity.Version != "1.2.3.0" ||
		controls.Name != "Microsoft.Windows.Common-Controls" || controls.Version != "6.0.0.0" ||
		controls.Token != "6595b64144ccf1df" || controls.Arch != "*" || controls.Language != "*" ||
		manifest.OS.ID != "{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}" || manifest.Settings.DPI != "PerMonitorV2" || manifest.Settings.CodePage != "UTF-8" {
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
