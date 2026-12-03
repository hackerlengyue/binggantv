package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"debug/pe"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
)

func wave15Read(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func wave15Write(t *testing.T, path string, content []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
}

func wave15Bash(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and Unix utilities")
	}
}

func wave15Packager(t *testing.T, dir, platform, commands string) *exec.Cmd {
	t.Helper()
	wave15Bash(t)
	filename := "package_" + platform + ".sh"
	script := string(wave15Read(t, filepath.Join("scripts", filename)))
	body, ok := strings.CutSuffix(script, "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate packager functions")
	}
	path := filepath.Join(dir, "scripts", filename)
	wave15Write(t, path, []byte(body+"\n"+commands+"\n"), 0600)
	cmd := exec.Command("bash", path)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "VERSION=", "BUNDLE_ID=", "APP_DISPLAY_NAME=")
	return cmd
}

func wave15WorkflowStep(t *testing.T, workflow, name string) string {
	t.Helper()
	workflow = strings.ReplaceAll(workflow, "\r\n", "\n")
	_, step, ok := strings.Cut(workflow, "      - name: "+name+"\n")
	if !ok {
		t.Fatalf("missing workflow step %q", name)
	}
	step, _, _ = strings.Cut(step, "\n      - name:")
	return step
}

func wave15WorkflowScript(t *testing.T, step string) string {
	t.Helper()
	step = strings.ReplaceAll(step, "\r\n", "\n")
	_, run, ok := strings.Cut(step, "        run: ")
	if !ok {
		t.Fatal("missing workflow step script")
	}
	_, script, ok := strings.Cut(run, "|\n")
	if !ok {
		t.Fatal("expected a multiline workflow step")
	}
	return strings.ReplaceAll("\n"+script, "\n          ", "\n")
}

func TestWave15LaneEA1LinuxClosure(t *testing.T) {
	for _, tc := range []struct {
		name, dependencies, strict string
		wantFailure                bool
	}{
		{"base and bundled", "libc.so.6 => /usr/lib/x86_64-linux-gnu/libc.so.6 (0)\nliblocal.so => BUNDLE/usr/lib/liblocal.so (0)\n/lib64/ld-linux-x86-64.so.2 (0)", "1", false},
		{"non-base with warning", "libavcodec.so.60 => /usr/lib/x86_64-linux-gnu/libavcodec.so.60 (0)", "0", false},
		{"non-base with failure", "libavcodec.so.60 => /usr/lib/x86_64-linux-gnu/libavcodec.so.60 (0)", "1", true},
		{"missing", "libcodec.so => not found", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := wave15Packager(t, dir, "linux", `
APPDIR="$ROOT/AppDir"
mkdir -p "$APPDIR/usr/bin" "$ROOT/bin"
touch "$APPDIR/usr/bin/ffmpeg"
readelf() { printf '(NEEDED)\n'; }
# check_bundle_closure runs ldd through env -u LD_LIBRARY_PATH, which only
# finds executables, not shell functions. The stub fails closed when an
# inherited LD_LIBRARY_PATH is visible, so this also proves the unset.
cat > "$ROOT/bin/ldd" <<'LDD'
#!/bin/sh
if [ -n "${LD_LIBRARY_PATH:-}" ]; then
	printf 'libcodec.so => not found\n'
	exit 1
fi
printf '%s\n' "$DEPENDENCIES"
LDD
chmod 0755 "$ROOT/bin/ldd"
DEPENDENCIES="${DEPENDENCIES//BUNDLE/$APPDIR}"
export APPDIR DEPENDENCIES
export PATH="$ROOT/bin:$PATH"
check_bundle_closure "$APPDIR"
`)
			cmd.Env = append(cmd.Env, "DEPENDENCIES="+tc.dependencies, "REQUIRE_PORTABLE_BUNDLE="+tc.strict,
				"LD_LIBRARY_PATH=/wave15-lane-e-must-be-unset")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if _, err := cmd.Output(); (err != nil) != tc.wantFailure {
				t.Fatalf("closure result: %v\n%s", err, &stderr)
			}
			if tc.name != "base and bundled" && !strings.Contains(stderr.String(), "Bundle closure check found") {
				t.Errorf("missing closure diagnostic: %s", &stderr)
			}
		})
	}
}

func TestWave15LaneEA1PinnedFFmpeg(t *testing.T) {
	workflow := strings.ReplaceAll(string(wave15Read(t, ".github/workflows/release.yml")), "\r\n", "\n")
	mac, linux, ok := strings.Cut(workflow, "\n  package-linux:")
	if !ok {
		t.Fatal("missing Linux release job")
	}
	linux, _, _ = strings.Cut(linux, "\n  package-windows:")
	for _, job := range []string{mac, linux} {
		if !strings.Contains(job, "if: env.BUNDLE_FFMPEG == '1'") ||
			!strings.Contains(job, "REQUIRE_PORTABLE_BUNDLE: ${{ env.BUNDLE_FFMPEG }}") ||
			strings.Contains(job, "brew install ffmpeg") || strings.Contains(job, "apt-get install -y ffmpeg") ||
			strings.Contains(job, "command -v ffmpeg") {
			t.Fatal("Unix release jobs must use the pinned archive and enable strict bundle closure")
		}
	}
	for _, fragment := range []string{
		"ffmpeg_vars: MACOS_FFMPEG_ARM64", "ffmpeg_vars: MACOS_FFMPEG_AMD64",
		"vars[format('{0}_URL', matrix.ffmpeg_vars)]", "vars[format('{0}_SHA256', matrix.ffmpeg_vars)]",
		"vars.LINUX_FFMPEG_AMD64_URL", "vars.LINUX_FFMPEG_AMD64_SHA256",
	} {
		if !strings.Contains(workflow, fragment) {
			t.Errorf("missing pin mapping %q", fragment)
		}
	}
	step := wave15WorkflowStep(t, mac, "Fetch pinned portable ffmpeg")
	if !strings.Contains(step, "run: &fetch_portable_ffmpeg |") || !strings.Contains(linux, "run: *fetch_portable_ffmpeg") {
		t.Fatal("macOS and Linux must run the same archive verification")
	}

	wave15Bash(t)
	for _, tool := range []string{"python3", "shasum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required by the fetch step", tool)
		}
	}
	script := `curl() { cp "$ARCHIVE_FIXTURE" "$7"; }` + wave15WorkflowScript(t, step)
	var zipData bytes.Buffer
	writer := zip.NewWriter(&zipData)
	for _, name := range []string{"dist/bin/ffmpeg", "dist/bin/ffprobe", "../../unrelated"} {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	checksum := fmt.Sprintf("%x", sha256.Sum256(zipData.Bytes()))
	for _, tc := range []struct{ name, checksum, errorText string }{
		{"missing pin", "", "requires TEST_FFMPEG_URL"},
		{"mismatched pin", strings.Repeat("0", 64), "SHA-256 verification failed"},
		{"pinned archive", checksum, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			zipPath := filepath.Join(dir, "fixture.zip")
			wave15Write(t, zipPath, zipData.Bytes(), 0600)
			envPath := filepath.Join(dir, "github_env")
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
			cmd.Env = append(os.Environ(), "FFMPEG_VARS=TEST_FFMPEG", "FFMPEG_URL=https://example.test/ffmpeg",
				"FFMPEG_SHA256="+tc.checksum, "ARCHIVE_FIXTURE="+zipPath, "RUNNER_TEMP="+dir, "GITHUB_ENV="+envPath)
			out, err := cmd.CombinedOutput()
			if tc.errorText != "" {
				if err == nil || !bytes.Contains(out, []byte("::error::")) || !bytes.Contains(out, []byte(tc.errorText)) {
					t.Fatalf("expected %q: %v\n%s", tc.errorText, err, out)
				}
				binaries, err := filepath.Glob(filepath.Join(dir, "ffmpeg.*", "ff*"))
				if err != nil || len(binaries) != 0 {
					t.Fatalf("rejected archive extracted binaries: %v, %v", binaries, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetch portable archive: %v\n%s", err, out)
			}
			lines := strings.Split(strings.TrimSpace(string(wave15Read(t, envPath))), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected two exported binary paths, got %q", lines)
			}
			for _, name := range []string{"ffmpeg", "ffprobe"} {
				line := strings.Join(lines, "\n")
				_, rest, ok := strings.Cut(line, strings.ToUpper(name)+"_BIN=")
				if !ok {
					t.Fatalf("missing path for %s: %q", name, lines)
				}
				path, _, _ := strings.Cut(rest, "\n")
				if got := string(wave15Read(t, path)); got != "dist/bin/"+name {
					t.Errorf("extracted %s payload = %q", name, got)
				}
			}
		})
	}
}

func TestWave15LaneEA2MacReleaseSigning(t *testing.T) {
	workflow := string(wave15Read(t, ".github/workflows/release.yml"))
	tests := wave15WorkflowStep(t, workflow, "Test macOS and Swift security suites")
	native := strings.Index(tests, "CGO_ENABLED=0 go tool mygo native build -target host ./modules/appleplayer")
	if native < 0 || native > strings.Index(tests, "go test -count=1 ./modules/appleplayer") ||
		native > strings.Index(tests, "TestPlayerBackendDarwin") {
		t.Fatal("macOS native build must precede both Go test commands")
	}
	sign := wave15WorkflowStep(t, workflow, "Import signing certificate")
	clean := wave15WorkflowStep(t, workflow, "Clean up signing certificate and keychain")
	for _, fragment := range []string{"if: always()", `rm -f "$RUNNER_TEMP/cert.p12"`, "security delete-keychain build.keychain || true"} {
		if !strings.Contains(clean, fragment) {
			t.Errorf("missing signing cleanup %q", fragment)
		}
	}

	wave15Bash(t)
	dir := t.TempDir()
	stub := `
base64() { cat; }
security() {
	case "$1" in
	list-keychains)
		if [[ $# == 3 ]]; then
			printf '    "%s"\n' "/Users/runner/Library/Keychains/login keychain-db" "/tmp/other.keychain-db"
		else
			printf '%s\n' "${@:5}" > "$RUNNER_TEMP/search-list"
		fi ;;
	import) [[ -f "$RUNNER_TEMP/cert.p12" ]] ;;
	set-key-partition-list) [[ ! -e "$RUNNER_TEMP/cert.p12" ]] ;;
	esac
}
`
	cmd := exec.Command("bash", "-eo", "pipefail", "-c", stub+wave15WorkflowScript(t, sign))
	cmd.Env = append(os.Environ(), "RUNNER_TEMP="+dir, "MACOS_CERTIFICATE=fixture", "MACOS_CERTIFICATE_PASSWORD=fixture", "KEYCHAIN_PASSWORD=fixture")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("import signing fixture: %v\n%s", err, out)
	}
	const searchList = "build.keychain\n/Users/runner/Library/Keychains/login keychain-db\n/tmp/other.keychain-db\n"
	if got := string(wave15Read(t, filepath.Join(dir, "search-list"))); got != searchList {
		t.Errorf("keychain search list = %q, want %q", got, searchList)
	}
}

func TestWave15LaneEA3LinuxMetadata(t *testing.T) {
	dir := t.TempDir()
	cmd := wave15Packager(t, dir, "linux", `
APPDIR="$ROOT/AppDir"
WORK_DIR="$ROOT/work"
DIST_DIR="$ROOT/dist"
APP_DISPLAY_NAME="饼干 TV & <Player>"
BUNDLE_ID=com.example.fixture
VERSION=1.2.3-rc1
mkdir -p "$WORK_DIR" "$DIST_DIR"
touch "$WORK_DIR/binggantv"
dpkg-deb() {
	local stage="${@: -2:1}"
	cp -R "$stage" "$ROOT/deb-fixture"
}
stage_appdir "$WORK_DIR/binggantv"
create_deb
`)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if _, err := cmd.Output(); err != nil {
		t.Fatalf("stage Linux packages: %v\n%s", err, &stderr)
	}
	const meta = "usr/share/metainfo/com.example.fixture.metainfo.xml"
	for _, stage := range []string{"AppDir", "deb-fixture"} {
		var doc struct {
			XMLName         xml.Name `xml:"component"`
			Type            string   `xml:"type,attr"`
			ID              string   `xml:"id"`
			Name            string   `xml:"name"`
			MetadataLicense string   `xml:"metadata_license"`
			ProjectLicense  string   `xml:"project_license"`
			Summary         string   `xml:"summary"`
			Description     string   `xml:"description>p"`
			Binary          string   `xml:"provides>binary"`
			Launchable      struct {
				Type string `xml:"type,attr"`
				ID   string `xml:",chardata"`
			} `xml:"launchable"`
			Release struct {
				Version string `xml:"version,attr"`
				Date    string `xml:"date,attr"`
			} `xml:"releases>release"`
		}
		data := wave15Read(t, filepath.Join(dir, stage, meta))
		if err := xml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s AppStream XML: %v", stage, err)
		}
		if doc.Type != "desktop-application" || doc.ID != "com.example.fixture" || doc.Name != "饼干 TV & <Player>" ||
			doc.MetadataLicense != "CC0-1.0" || doc.ProjectLicense != "GPL-3.0-only" || doc.Summary == "" || doc.Description == "" ||
			doc.Binary != "binggantv" || doc.Launchable.Type != "desktop-id" || doc.Launchable.ID != "binggantv.desktop" ||
			doc.Release.Version != "1.2.3-rc1" || doc.Release.Date == "" {
			t.Errorf("%s AppStream metadata: %+v", stage, doc)
		}
	}
	if !bytes.Equal(wave15Read(t, filepath.Join(dir, "AppDir", meta)),
		wave15Read(t, filepath.Join(dir, "AppDir/usr/share/metainfo/com.example.fixture.appdata.xml"))) {
		t.Fatal("appimagetool's legacy metadata path does not resolve to the canonical file")
	}
	if !bytes.Equal(wave15Read(t, filepath.Join(dir, "AppDir/com.example.fixture.desktop")),
		wave15Read(t, filepath.Join(dir, "AppDir/usr/share/applications/binggantv.desktop"))) {
		t.Fatal("AppImage root launcher and installed desktop entry differ")
	}

	tools := filepath.Join(dir, "tools")
	log := filepath.Join(dir, "hook.log")
	for _, hook := range []string{"postinst", "postrm"} {
		path := filepath.Join(dir, "deb-fixture", "DEBIAN", hook)
		stat, err := os.Stat(path)
		if err != nil || stat.Mode().Perm() != 0755 {
			t.Fatalf("%s must have mode 0755: %v, %v", hook, stat, err)
		}
		cmd := exec.Command(path)
		cmd.Env = []string{"PATH=" + filepath.Join(dir, "missing-tools")}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s without cache tools: %v\n%s", hook, err, out)
		}
	}
	for _, tool := range []string{"update-desktop-database", "gtk-update-icon-cache"} {
		wave15Write(t, filepath.Join(tools, tool), []byte("#!/bin/sh\nprintf '%s %s\\n' "+tool+" \"$*\" >> \"$HOOK_LOG\"\nexit 1\n"), 0755)
	}
	for _, hook := range []string{"postinst", "postrm"} {
		cmd := exec.Command(filepath.Join(dir, "deb-fixture", "DEBIAN", hook))
		cmd.Env = []string{"PATH=" + tools, "HOOK_LOG=" + log}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s with failing cache tools: %v\n%s", hook, err, out)
		}
	}
	const refresh = "update-desktop-database /usr/share/applications\ngtk-update-icon-cache -q -t -f /usr/share/icons/hicolor\n"
	if got := string(wave15Read(t, log)); got != refresh+refresh {
		t.Errorf("maintainer scripts ran %q", got)
	}
}

func TestWave15LaneEA4MacDisplayName(t *testing.T) {
	for _, tc := range []struct{ name, manifest, want string }{
		{"configured", "{\n  \"name\": \"自定义 TV & Player\"\n}", "自定义 TV & Player"},
		{"fallback", "{}", "饼干TV"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			wave15Write(t, filepath.Join(dir, "mygo.json"), []byte(tc.manifest), 0600)
			cmd := wave15Packager(t, dir, "macos", `
load_manifest
mkdir -p "$ROOT/test.app/Contents"
write_info_plist "$ROOT/test.app"
printf '%s' "$APP_DISPLAY_NAME"
`)
			got, err := cmd.Output()
			if err != nil || string(got) != tc.want {
				t.Fatalf("display name = %q, want %q (%v)", got, tc.want, err)
			}
			var plist struct {
				Strings []string `xml:"dict>string"`
			}
			if err := xml.Unmarshal(wave15Read(t, filepath.Join(dir, "test.app/Contents/Info.plist")), &plist); err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, value := range plist.Strings {
				if value == tc.want {
					count++
				}
			}
			if count != 2 {
				t.Errorf("expected both display name and bundle name in plist, found %d", count)
			}
		})
	}
}

func wave15PEResources(t *testing.T, executable string) map[uint32]map[uint32][]byte {
	t.Helper()
	file, err := pe.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	section := file.Section(".rsrc")
	header, ok := file.OptionalHeader.(*pe.OptionalHeader64)
	if section == nil || !ok || header.DataDirectory[2].VirtualAddress != section.VirtualAddress ||
		header.DataDirectory[2].Size == 0 {
		t.Fatal("Windows executable has no linked resource directory")
	}
	data, err := section.Data()
	if err != nil {
		t.Fatal(err)
	}
	u16 := func(offset uint32) uint16 {
		return binary.LittleEndian.Uint16(data[offset:])
	}
	u32 := func(offset uint32) uint32 {
		return binary.LittleEndian.Uint32(data[offset:])
	}
	const directory = 1 << 31
	children := make(map[uint32]map[uint32][]byte)
	for i := range uint32(u16(14)) {
		typ := u32(16 + 8*i)
		idDir := u32(20+8*i) &^ directory
		children[typ] = make(map[uint32][]byte)
		for j := range uint32(u16(idDir + 14)) {
			id := u32(idDir + 16 + 8*j)
			langDir := u32(idDir+20+8*j) &^ directory
			if u16(langDir+14) != 1 {
				t.Fatalf("missing language for resource type %d", typ)
			}
			entry := u32(langDir + 20)
			addr, size := u32(entry), u32(entry+4)
			if addr < section.VirtualAddress || addr-section.VirtualAddress+size > uint32(len(data)) {
				t.Fatalf("resource %d points outside .rsrc, RVA %#x size %#x", typ, addr, size)
			}
			offset := addr - section.VirtualAddress
			children[typ][id] = data[offset : offset+size]
		}
	}
	return children
}

func wave15UTF16(text string) []byte {
	var encoded []byte
	for _, unit := range utf16.Encode([]rune(text + "\x00")) {
		encoded = binary.LittleEndian.AppendUint16(encoded, unit)
	}
	return encoded
}

func TestWave15LaneEA4WindowsResources(t *testing.T) {
	dir := t.TempDir()
	icon, err := filepath.Abs("resources/icon.png")
	if err != nil {
		t.Fatal(err)
	}
	const name, version, identifier = `自定义 TV & "Player"`, "1.2.3-rc.1", "com.example.fixture"
	wave15Write(t, filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0600)
	for _, tc := range []struct {
		arch    string
		machine uint16
	}{
		{"amd64", pe.IMAGE_FILE_MACHINE_AMD64}, {"arm64", pe.IMAGE_FILE_MACHINE_ARM64},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			object := filepath.Join(dir, "rsrc_windows_"+tc.arch+".syso")
			cmd := exec.Command("go", "run", "./scripts/gen_winres_syso.go", object, tc.arch, version, name, identifier, icon)
			cmd.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate Windows COFF resource: %v\n%s", err, out)
			}
			t.Cleanup(func() {
				if err := os.Remove(object); err != nil {
					t.Error(err)
				}
			})
			coff, err := pe.Open(object)
			if err != nil {
				t.Fatal(err)
			}
			section := coff.Section(".rsrc")
			if coff.Machine != tc.machine || section == nil || len(section.Relocs) != 10 {
				t.Errorf("invalid %s COFF resource headers", tc.arch)
			}
			if err := coff.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.arch != "amd64" {
				return
			}

			path := filepath.Join(dir, "fixture.exe")
			cmd = exec.Command("go", "build", "-o", path, ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH="+tc.arch, "CGO_ENABLED=0", "GOWORK=off", "GO111MODULE=off")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("link Windows resources: %v\n%s", err, out)
			}
			resources := wave15PEResources(t, path)
			group := resources[14][1]
			sizes := []int{16, 24, 32, 48, 64, 128, 256}
			if len(group) != 6+14*len(sizes) || binary.LittleEndian.Uint16(group[4:]) != uint16(len(sizes)) {
				t.Fatalf("invalid Windows icon group: % x", group)
			}
			for i, size := range sizes {
				entry := group[6+i*14:]
				id := binary.LittleEndian.Uint16(entry[12:])
				icon := resources[3][uint32(id)]
				config, err := png.DecodeConfig(bytes.NewReader(icon))
				if err != nil || id != uint16(i+1) || config.Width != size || config.Height != size ||
					entry[0] != byte(size) || entry[1] != byte(size) || binary.LittleEndian.Uint32(entry[8:]) != uint32(len(icon)) {
					t.Fatalf("Windows icon %d: %+v, %v", id, config, err)
				}
			}
			if manifest := resources[24][1]; !bytes.Contains(manifest, []byte(">PerMonitorV2</dpiAwareness>")) {
				t.Errorf("Windows DPI manifest = %s", manifest)
			}
			info := resources[16][1]
			for _, value := range []string{"VS_VERSION_INFO", "ProductName", name, "ProductVersion", version, identifier} {
				if !bytes.Contains(info, wave15UTF16(value)) {
					t.Errorf("Windows version resource is missing %q", value)
				}
			}
			fixed := bytes.Index(info, []byte{0xbd, 0x04, 0xef, 0xfe})
			if fixed < 0 || len(info[fixed:]) < 16 || binary.LittleEndian.Uint32(info[fixed+8:]) != 0x00010002 ||
				binary.LittleEndian.Uint32(info[fixed+12:]) != 0x00030000 {
				t.Error("Windows fixed version does not match 1.2.3.0")
			}
		})
	}
}

func TestWave15LaneEA4WindowsPackager(t *testing.T) {
	raw := wave15Read(t, "scripts/package_windows.ps1")
	if !bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("Windows PowerShell 5.1 requires the UTF-8 BOM")
	}
	for _, fragment := range []string{
		`<Component Id="UrlProtocol_$schemeId" Guid="*">`,
		`Value="URL:$scheme Protocol" KeyPath="yes"`,
		`<ComponentGroupRef Id="RegistryComponents" />`,
		`<ComponentGroup Id="RegistryComponents" Directory="INSTALLFOLDER">`,
		`"rsrc_windows_$Arch.syso"`,
	} {
		if !bytes.Contains(raw, []byte(fragment)) {
			t.Errorf("missing Windows packager fragment %q", fragment)
		}
	}

	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("%s is unavailable, verified BOM and WiX source", shell)
	}
	dir := filepath.Join(t.TempDir(), "Windows [fixture] & TV")
	script := filepath.Join(dir, "scripts/package_windows.ps1")
	wave15Write(t, script, raw, 0600)
	for _, path := range []string{"scripts/gen_winres_syso.go", "resources/icon.png"} {
		wave15Write(t, filepath.Join(dir, path), wave15Read(t, path), 0600)
	}
	wave15Write(t, filepath.Join(dir, "go.mod"), []byte("module example.org/fixture\n\ngo 1.23\n"), 0600)
	manifest := `{"name":"本地 TV & Cinema","version":"1.2.3-rc.1","identifier":"com.example.fixture","urlSchemes":["a+b","a-b","player.local","PLAYER.LOCAL"],"fileAssociations":[]}`
	wave15Write(t, filepath.Join(dir, "mygo.json"), []byte(manifest), 0600)
	for _, tc := range []struct {
		name, main string
		success    bool
	}{
		{"failed build", "package main\nfunc main() { invalid() }\n", false},
		{"successful build", "package main\nfunc main() {}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wave15Write(t, filepath.Join(dir, "main.go"), []byte(tc.main), 0600)
			cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", script)
			cmd.Dir = filepath.Dir(dir)
			cmd.Env = append(os.Environ(), "GOWORK=off", "GO111MODULE=on", "CGO_ENABLED=0", "BUNDLE_FFMPEG=0",
				"FFMPEG_BIN=", "FFPROBE_BIN=", "LIBMPV_DLL=", "MYGO_LDFLAGS=")
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.success || (!tc.success && !bytes.Contains(out, []byte("undefined: invalid"))) {
				t.Fatalf("Windows package result: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "rsrc_windows_amd64.syso")); !os.IsNotExist(err) {
				t.Errorf("packager left a resource object: %v", err)
			}
		})
	}
	resources := wave15PEResources(t, filepath.Join(dir, "build/windows-amd64/binggantv.exe"))
	if !bytes.Contains(resources[16][1], wave15UTF16("本地 TV & Cinema")) {
		t.Error("packaged executable is missing the manifest display name")
	}

	type component struct {
		ID   string `xml:"Id,attr"`
		GUID string `xml:"Guid,attr"`
		Keys []struct {
			Key    string `xml:"Key,attr"`
			Values []struct {
				KeyPath string `xml:"KeyPath,attr"`
			} `xml:"RegistryValue"`
		} `xml:"RegistryKey"`
	}
	var wix struct {
		Groups []struct {
			ID         string      `xml:"Id,attr"`
			Components []component `xml:"Component"`
		} `xml:"Fragment>ComponentGroup"`
	}
	// The packager now keeps its .wxs in a private work directory that is
	// deleted on every exit path, so render the same WiX section from the real
	// manifest here to inspect the generated components.
	source := string(raw[3:])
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
	renderDir := t.TempDir()
	wave15Write(t, filepath.Join(renderDir, "mygo.json"), []byte(manifest), 0600)
	prelude := `
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$Root = $PSScriptRoot
$WixDir = Join-Path $Root 'wix'
$WxsPath = Join-Path $WixDir 'fixture.wxs'
$UrlHandlerExe = Join-Path $Root 'winurlhandler.exe'
$Version = ''
$MsiVersion = '1.2.3'
$hasFFmpeg = $hasFFprobe = $hasLibmpv = $false
$vulkanDll = $null
function Write-Step([string]$Message) {}
`
	render := filepath.Join(renderDir, "render.ps1")
	wave15Write(t, render, append([]byte{0xef, 0xbb, 0xbf}, []byte(prelude+metadata+wixSrc)...), 0600)
	if out, err := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", render).CombinedOutput(); err != nil {
		t.Fatalf("render WiX: %v\n%s", err, out)
	}
	path := filepath.Join(renderDir, "wix", "fixture.wxs")
	if err := xml.Unmarshal(wave15Read(t, path), &wix); err != nil {
		t.Fatal(err)
	}
	protocols := map[string]string{
		"UrlProtocol_a_2bb": "a+b", "UrlProtocol_a_2db": "a-b", "UrlProtocol_player_2elocal": "player.local",
	}
	for _, group := range wix.Groups {
		if group.ID != "RegistryComponents" {
			continue
		}
		for _, comp := range group.Components {
			scheme, exists := protocols[comp.ID]
			if !exists {
				t.Errorf("unexpected Windows protocol component %q", comp.ID)
				continue
			}
			delete(protocols, comp.ID)
			if comp.GUID != "*" || len(comp.Keys) != 3 || len(comp.Keys[0].Values) != 2 ||
				comp.Keys[0].Key != `Software\Classes\`+scheme || comp.Keys[0].Values[0].KeyPath != "yes" {
				t.Errorf("invalid component for %s: %+v", scheme, comp)
			}
		}
	}
	if len(protocols) != 0 {
		t.Errorf("missing WiX protocol components: %v", protocols)
	}
}

// wave15MakeCleanFixture copies the Makefile and the lock helper into a
// disposable checkout so the clean recipe can be exercised for real. Every
// tool the lock helper needs must exist, or the test is skipped instead of
// producing a false failure.
func wave15MakeCleanFixture(t *testing.T) (dir, makeBin string) {
	t.Helper()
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
	dir = t.TempDir()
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
	return dir, makeBin
}

// make clean must exit non-zero when an entry under BUILD_DIR cannot be
// removed. The recipe used to print rm's permission error and still exit zero,
// reporting a successful cleanup that left files behind.
func TestWave15LaneEMakeCleanPropagatesRemovalFailure(t *testing.T) {
	wave15Bash(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only directory mode")
	}
	dir, makeBin := wave15MakeCleanFixture(t)
	locked := filepath.Join(dir, "build", "locked")
	if err := os.MkdirAll(locked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "keep"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })

	cmd := exec.Command(makeBin, "clean")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("make clean must fail when a build entry cannot be removed:\n%s", out)
	}
	if !strings.Contains(string(out), "cannot remove") {
		t.Errorf("the removal failure should be reported:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(locked, "keep")); statErr != nil {
		t.Errorf("the unremovable file should still be present: %v", statErr)
	}
}

// make clean preserves only the configured Windows resource lock. A file that
// merely shares the lock's name in another BUILD_DIR is unrelated and must be
// removed normally.
func TestWave15LaneEMakeCleanRemovesForeignResourceLockName(t *testing.T) {
	wave15Bash(t)
	dir, makeBin := wave15MakeCleanFixture(t)
	foreign := filepath.Join(dir, "alternate", "windows-resource.lock")
	if err := os.MkdirAll(filepath.Dir(foreign), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(makeBin, "BUILD_DIR=alternate", "clean")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make clean BUILD_DIR=alternate: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(foreign); !os.IsNotExist(statErr) {
		t.Errorf("an unrelated windows-resource.lock must be removed, got %v", statErr)
	}
	// The configured lock is still the fixed repo-root lock and must survive.
	if _, statErr := os.Stat(filepath.Join(dir, "build", "windows-resource.lock")); statErr != nil {
		t.Errorf("the configured Windows resource lock must be preserved: %v", statErr)
	}
}

// make clean must distinguish a BUILD_DIR that does not exist yet (already
// clean) from an ancestor it cannot traverse. Treating EACCES like ENOENT and
// exiting 0 reported a successful cleanup while the build tree stayed behind.
func TestWave15LaneEMakeCleanFailsOnUntraversableBuildDir(t *testing.T) {
	wave15Bash(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory mode")
	}
	dir, makeBin := wave15MakeCleanFixture(t)
	blocked := filepath.Join(dir, "blocked")
	artifact := filepath.Join(blocked, "deeper", "build", "artifact")
	if err := os.MkdirAll(filepath.Dir(artifact), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0000); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(makeBin, "BUILD_DIR=blocked/deeper/build", "clean")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	_ = os.Chmod(blocked, 0755)
	if err == nil {
		t.Fatalf("make clean must fail when an ancestor of BUILD_DIR cannot be traversed:\n%s", out)
	}
	if !strings.Contains(string(out), "cannot traverse") {
		t.Errorf("the traversal failure should be reported:\n%s", out)
	}
	if _, statErr := os.Stat(artifact); statErr != nil {
		t.Errorf("a failed clean must leave the artifact in place: %v", statErr)
	}

	// A component that is a regular file is ENOTDIR, not an absent path.
	cmd = exec.Command(makeBin, "BUILD_DIR=Makefile/nested", "clean")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("make clean through a file component must fail:\n%s", out)
	}

	// A truly absent nested path is still clean and must keep succeeding.
	cmd = exec.Command(makeBin, "BUILD_DIR=missing/deeper/build", "clean")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cleaning an absent BUILD_DIR must succeed: %v\n%s", err, out)
	}
}

// make clean runs while holding the configured Windows resource lock. When
// that lock lives in a directory under BUILD_DIR, removing the directory
// unlinked the held lock inode, so a second resource build could start on a
// fresh inode. The whole chain leading to the lock must be preserved.
func TestWave15LaneEMakeCleanPreservesLockDirectoryChain(t *testing.T) {
	wave15Bash(t)
	dir, makeBin := wave15MakeCleanFixture(t)
	lockPath := filepath.Join(dir, "build", "locks", "resource.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	lockInfo, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, "build", "obj", "rsrc_windows_amd64.syso")
	if err := os.MkdirAll(filepath.Dir(artifact), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, []byte("object"), 0600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(dir, "build", "locks", "sibling.txt")
	if err := os.WriteFile(sibling, []byte("sibling"), 0600); err != nil {
		t.Fatal(err)
	}
	distArtifact := filepath.Join(dir, "dist", "binggantv.zip")
	if err := os.MkdirAll(filepath.Dir(distArtifact), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(distArtifact, []byte("zip"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(makeBin, "BUILD_DIR=build", "WINDOWS_RESOURCE_LOCK=build/locks/resource.lock", "clean")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make clean: %v\n%s", err, out)
	}
	after, statErr := os.Stat(lockPath)
	if statErr != nil {
		t.Fatalf("the held lock inode must survive clean: %v", statErr)
	}
	if !os.SameFile(lockInfo, after) {
		t.Errorf("clean replaced the held lock inode")
	}
	if _, statErr := os.Stat(sibling); statErr != nil {
		t.Errorf("the directory chain leading to the lock must be preserved: %v", statErr)
	}
	if _, statErr := os.Stat(artifact); !os.IsNotExist(statErr) {
		t.Errorf("clean must still remove unrelated build artifacts, got %v", statErr)
	}
	if _, statErr := os.Stat(distArtifact); !os.IsNotExist(statErr) {
		t.Errorf("clean must still remove dist, got %v", statErr)
	}

	// The same lock path inside dist would be unlinked by the dist removal,
	// so that cleanup is refused instead.
	t.Run("lock-under-dist-is-refused", func(t *testing.T) {
		distDir, distMake := wave15MakeCleanFixture(t)
		distLock := filepath.Join(distDir, "dist", "resource.lock")
		if err := os.MkdirAll(filepath.Dir(distLock), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(distLock, []byte("held"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(distMake, "BUILD_DIR=build", "WINDOWS_RESOURCE_LOCK=dist/resource.lock", "clean")
		cmd.Dir = distDir
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("clean must refuse to remove a dist holding the lock:\n%s", out)
		}
		if !strings.Contains(string(out), "dist contains the Windows resource lock") {
			t.Errorf("the dist lock refusal is missing:\n%s", out)
		}
		if _, statErr := os.Stat(distLock); statErr != nil {
			t.Errorf("the held lock must survive: %v", statErr)
		}
	})
}
