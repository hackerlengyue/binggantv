//go:build ignore

// gen_winres_syso creates the COFF resource object linked by go build.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"
)

var le = binary.LittleEndian

const language = 0x0409 // en-US, the default version-resource lookup language

func main() {
	icoPath := flag.String("ico", "", "also write a matching Windows icon file")
	flag.Parse()
	if flag.NArg() != 6 {
		fmt.Fprintln(os.Stderr, "usage: gen_winres_syso [-ico path] output arch version display-name identifier icon.png")
		os.Exit(2)
	}
	args := flag.Args()
	if err := generate(args[0], args[1], args[2], args[3], args[4], args[5], *icoPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(output, arch, version, name, identifier, iconPath, icoPath string) error {
	var machine, relocation uint16
	switch arch {
	case "amd64":
		machine, relocation = 0x8664, 0x0003 // IMAGE_REL_AMD64_ADDR32NB
	case "arm64":
		machine, relocation = 0xaa64, 0x0002 // IMAGE_REL_ARM64_ADDR32NB
	default:
		return fmt.Errorf("unsupported Windows resource architecture %q", arch)
	}

	icons, group, ico, err := makeIcons(iconPath)
	if err != nil {
		return fmt.Errorf("load Windows icon: %w", err)
	}
	if icoPath != "" {
		if err := os.WriteFile(icoPath, ico, 0600); err != nil {
			return err
		}
	}
	names := [][2]string{
		{"FileDescription", name}, {"ProductName", name},
		{"FileVersion", version}, {"ProductVersion", version},
		{"MyGoIdentifier", identifier},
		{"OriginalFilename", "binggantv.exe"}, {"InternalName", "binggantv"},
		{"CompanyName", "binggantv"}, {"LegalCopyright", "© binggantv"},
	}
	var identity bytes.Buffer
	if err := xml.EscapeText(&identity, []byte(identifier)); err != nil {
		return err
	}
	v := versionNumbers(version)
	manifest := fmt.Sprintf(manifestTemplate, identity.String(), v[0], v[1], v[2], v[3])
	resources := []resourceGroup{
		{3, icons},                            // RT_ICON
		{14, [][]byte{group}},                 // RT_GROUP_ICON
		{16, [][]byte{versionInfo(v, names)}}, // RT_VERSION
		{24, [][]byte{[]byte(manifest)}},      // RT_MANIFEST
	}
	return os.WriteFile(output, coffResources(machine, relocation, resources), 0600)
}

const manifestTemplate = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="%s" version="%d.%d.%d.%d" processorArchitecture="*"/>
  <dependency>
    <dependentAssembly>
      <assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/>
    </dependentAssembly>
  </dependency>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
    </application>
  </compatibility>
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
      <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
      <longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware>
      <activeCodePage xmlns="http://schemas.microsoft.com/SMI/2019/WindowsSettings">UTF-8</activeCodePage>
    </windowsSettings>
  </application>
</assembly>
`

func makeIcons(path string) (icons [][]byte, group, ico []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, nil, nil, err
	}
	bounds := src.Bounds()
	if bounds.Dx() != bounds.Dy() {
		return nil, nil, nil, fmt.Errorf("expected a square PNG, got %v", bounds.Size())
	}
	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	header := []byte{0, 0, 1, 0, byte(len(sizes)), 0}
	group = append(group, header...)
	ico = append(ico, header...)
	offset := 6 + 16*len(sizes)
	for i, size := range sizes {
		var buf bytes.Buffer
		if err := png.Encode(&buf, resize(src, size)); err != nil {
			return nil, nil, nil, err
		}
		icons = append(icons, buf.Bytes())
		// The two directories differ only in how they locate the PNG payload.
		entry := []byte{byte(size), byte(size), 0, 0, 1, 0, 32, 0}
		entry = le.AppendUint32(entry, uint32(buf.Len()))
		group = le.AppendUint16(append(group, entry...), uint16(i+1))
		ico = le.AppendUint32(append(ico, entry...), uint32(offset))
		offset += buf.Len()
	}
	for _, icon := range icons {
		ico = append(ico, icon...)
	}
	return icons, group, ico, nil
}

// Match the MyGo icon generator's alpha-aware area averaging.
func resize(img image.Image, size int) *image.NRGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	if w == 0 || h == 0 {
		return dst
	}
	sx, sy := float64(w)/float64(size), float64(h)/float64(size)
	at := func(x, y int) (float64, float64, float64, float64) {
		c := color.NRGBAModel.Convert(img.At(b.Min.X+min(max(x, 0), w-1), b.Min.Y+min(max(y, 0), h-1))).(color.NRGBA)
		a := float64(c.A)
		// Premultiply so transparent pixels do not darken edges.
		return float64(c.R) * a, float64(c.G) * a, float64(c.B) * a, a
	}
	for y := range size {
		for x := range size {
			var r, g, bl, a, n float64
			if sx >= 1 {
				x0, x1 := int(float64(x)*sx), max(int(float64(x+1)*sx), int(float64(x)*sx)+1)
				y0, y1 := int(float64(y)*sy), max(int(float64(y+1)*sy), int(float64(y)*sy)+1)
				for yy := y0; yy < y1; yy++ {
					for xx := x0; xx < x1; xx++ {
						cr, cg, cb, ca := at(xx, yy)
						r, g, bl, a, n = r+cr, g+cg, bl+cb, a+ca, n+1
					}
				}
			} else {
				fx, fy := max(0, (float64(x)+0.5)*sx-0.5), max(0, (float64(y)+0.5)*sy-0.5)
				x0, y0 := int(fx), int(fy)
				dx, dy := fx-float64(x0), fy-float64(y0)
				for _, s := range [4]struct {
					x, y int
					wt   float64
				}{{x0, y0, (1 - dx) * (1 - dy)}, {x0 + 1, y0, dx * (1 - dy)}, {x0, y0 + 1, (1 - dx) * dy}, {x0 + 1, y0 + 1, dx * dy}} {
					cr, cg, cb, ca := at(s.x, s.y)
					r, g, bl, a, n = r+cr*s.wt, g+cg*s.wt, bl+cb*s.wt, a+ca*s.wt, n+s.wt
				}
			}
			if a == 0 {
				continue
			}
			dst.SetNRGBA(x, y, color.NRGBA{R: uint8(r/a + 0.5), G: uint8(g/a + 0.5), B: uint8(bl/a + 0.5), A: uint8(a/n + 0.5)})
		}
	}
	return dst
}

func versionNumbers(version string) [4]uint32 {
	numeric := strings.SplitN(version, "-", 2)[0]
	numeric = strings.SplitN(numeric, "+", 2)[0]
	var v [4]uint32
	for i, part := range strings.SplitN(numeric, ".", len(v)) {
		n, err := strconv.ParseUint(part, 10, 16)
		if err == nil {
			v[i] = uint32(n)
		}
	}
	return v
}

func versionInfo(v [4]uint32, names [][2]string) []byte {
	ms, ls := v[0]<<16|v[1], v[2]<<16|v[3]
	fixed := []uint32{0xfeef04bd, 0x00010000, ms, ls, ms, ls, 0x3f, 0, 0x40004, 1, 0, 0, 0}
	var fixedBytes []byte
	for _, field := range fixed {
		fixedBytes = le.AppendUint32(fixedBytes, field)
	}
	var values [][]byte
	for _, pair := range names {
		values = append(values, versionBlock(pair[0], utf16Bytes(pair[1]), true))
	}
	const codepage = 1200
	table := versionBlock(fmt.Sprintf("%04x%04x", language, codepage), nil, true, values...)
	translation := le.AppendUint16(nil, language)
	translation = le.AppendUint16(translation, codepage)
	return versionBlock("VS_VERSION_INFO", fixedBytes, false,
		versionBlock("StringFileInfo", nil, true, table),
		versionBlock("VarFileInfo", nil, true, versionBlock("Translation", translation, false)))
}

func utf16Bytes(text string) []byte {
	var result []byte
	for _, c := range utf16.Encode([]rune(text + "\x00")) {
		result = le.AppendUint16(result, c)
	}
	return result
}

func align4(data []byte) []byte {
	return append(data, make([]byte, -len(data)&3)...)
}

func versionBlock(key string, value []byte, text bool, children ...[]byte) []byte {
	raw := align4(append(make([]byte, 6), utf16Bytes(key)...))
	length := len(value)
	if text {
		length /= 2 // text is counted in UTF-16 code units
		le.PutUint16(raw[4:], 1)
	}
	le.PutUint16(raw[2:], uint16(length))
	raw = append(raw, value...)
	for _, child := range children {
		raw = append(align4(raw), child...)
	}
	le.PutUint16(raw, uint16(len(raw)))
	return raw
}

type resourceGroup struct {
	kind   uint32
	values [][]byte // resource IDs start at 1
}

func coffResources(machine, relocation uint16, groups []resourceGroup) []byte {
	const (
		dirHeader    = 16
		dirEntry     = 8
		singleDir    = dirHeader + dirEntry
		dataEntry    = 16
		directoryBit = 1 << 31
	)
	n := 0
	for _, group := range groups {
		n += len(group.values)
	}
	idDir := dirHeader + len(groups)*dirEntry
	langDir := idDir + len(groups)*dirHeader + n*dirEntry
	dataEntries := langDir + n*singleDir
	section := make([]byte, dataEntries+n*dataEntry)
	le.PutUint16(section[14:], uint16(len(groups)))
	entry := dataEntries
	for i, group := range groups {
		typeEntry := dirHeader + i*dirEntry
		le.PutUint32(section[typeEntry:], group.kind)
		le.PutUint32(section[typeEntry+4:], uint32(idDir)|directoryBit)
		le.PutUint16(section[idDir+14:], uint16(len(group.values)))
		idDir += dirHeader
		for j, data := range group.values {
			le.PutUint32(section[idDir:], uint32(j+1))
			le.PutUint32(section[idDir+4:], uint32(langDir)|directoryBit)
			le.PutUint16(section[langDir+14:], 1)
			le.PutUint32(section[langDir+16:], language)
			le.PutUint32(section[langDir+20:], uint32(entry))
			le.PutUint32(section[entry:], uint32(len(section))) // relocated to the resource RVA
			le.PutUint32(section[entry+4:], uint32(len(data)))
			section = align4(append(section, data...))
			idDir += dirEntry
			langDir += singleDir
			entry += dataEntry
		}
	}

	const coffHeader = 20
	const sectionHeader = 40
	const relocSize = 10
	rawOffset := uint32(coffHeader + sectionHeader)
	relocOffset := rawOffset + uint32(len(section))
	symbolOffset := relocOffset + uint32(n*relocSize)
	object := make([]byte, rawOffset)
	le.PutUint16(object, machine)
	le.PutUint16(object[2:], 1) // one section
	le.PutUint32(object[8:], symbolOffset)
	le.PutUint32(object[12:], 1) // one symbol
	header := object[coffHeader:]
	copy(header, ".rsrc")
	le.PutUint32(header[16:], uint32(len(section)))
	le.PutUint32(header[20:], rawOffset)
	le.PutUint32(header[24:], relocOffset)
	le.PutUint16(header[32:], uint16(n))
	le.PutUint32(header[36:], 0x40300040) // read-only initialized data, 4-byte alignment
	object = append(object, section...)
	for i := range n {
		object = le.AppendUint32(object, uint32(dataEntries+i*dataEntry))
		object = le.AppendUint32(object, 0) // section symbol index
		object = le.AppendUint16(object, relocation)
	}
	object = append(object, '.', 'r', 's', 'r', 'c', 0, 0, 0)
	object = le.AppendUint32(object, 0) // symbol value
	object = le.AppendUint16(object, 1) // section number
	object = le.AppendUint16(object, 0) // symbol type
	object = append(object, 3, 0)       // IMAGE_SYM_CLASS_STATIC, no auxiliary symbols
	return le.AppendUint32(object, 4)   // empty COFF string table
}
