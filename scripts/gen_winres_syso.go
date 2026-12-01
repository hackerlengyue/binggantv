//go:build ignore

// gen_winres_syso creates the COFF resource object linked by go build.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"
)

var le = binary.LittleEndian

const language = 0x0409 // en-US, the default version-resource lookup language

func main() {
	if len(os.Args) != 7 {
		fmt.Fprintln(os.Stderr, "usage: gen_winres_syso output arch version display-name identifier icon.png")
		os.Exit(2)
	}
	if err := generate(os.Args[1], os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(output, arch, version, name, identifier, iconPath string) error {
	var machine, relocation uint16
	switch arch {
	case "amd64":
		machine, relocation = 0x8664, 0x0003 // IMAGE_REL_AMD64_ADDR32NB
	case "arm64":
		machine, relocation = 0xaa64, 0x0002 // IMAGE_REL_ARM64_ADDR32NB
	default:
		return fmt.Errorf("unsupported Windows resource architecture %q", arch)
	}

	icon, err := iconPNG(iconPath)
	if err != nil {
		return fmt.Errorf("load Windows icon: %w", err)
	}
	// A GRPICONDIR references RT_ICON ID 1. An encoded width and height of
	// zero mean 256 pixels. Windows can load the PNG directly.
	group := []byte{0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 1, 0, 32, 0}
	group = le.AppendUint32(group, uint32(len(icon)))
	group = le.AppendUint16(group, 1)
	names := [][2]string{
		{"FileDescription", name}, {"ProductName", name},
		{"FileVersion", version}, {"ProductVersion", version},
		{"MyGoIdentifier", identifier},
	}
	resources := []resource{
		{3, icon},                         // RT_ICON
		{14, group},                       // RT_GROUP_ICON
		{16, versionInfo(version, names)}, // RT_VERSION
		{24, []byte(manifest)},            // RT_MANIFEST
	}
	return os.WriteFile(output, coffResources(machine, relocation, resources), 0600)
}

const manifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <application xmlns="urn:schemas-microsoft-com:asm.v3">
    <windowsSettings>
      <dpiAware xmlns="http://schemas.microsoft.com/SMI/2005/WindowsSettings">true/pm</dpiAware>
      <dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness>
    </windowsSettings>
  </application>
</assembly>`

func iconPNG(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	if bounds.Dx() != bounds.Dy() {
		return nil, fmt.Errorf("expected a square PNG, got %v", bounds.Size())
	}
	icon := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			icon.Set(x, y, src.At(bounds.Min.X+(2*x+1)*bounds.Dx()/512, bounds.Min.Y+(2*y+1)*bounds.Dy()/512))
		}
	}
	var buf bytes.Buffer
	err = png.Encode(&buf, icon)
	return buf.Bytes(), err
}

func versionInfo(version string, names [][2]string) []byte {
	numeric := strings.SplitN(version, "-", 2)[0]
	numeric = strings.SplitN(numeric, "+", 2)[0]
	var v [4]uint32
	for i, part := range strings.SplitN(numeric, ".", len(v)) {
		n, err := strconv.ParseUint(part, 10, 16)
		if err == nil {
			v[i] = uint32(n)
		}
	}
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

type resource struct {
	kind uint32
	data []byte
}

func coffResources(machine, relocation uint16, resources []resource) []byte {
	const (
		dirHeader    = 16
		dirEntry     = 8
		singleDir    = dirHeader + dirEntry
		dataEntry    = 16
		directoryBit = 1 << 31
	)
	n := len(resources)
	idDirs := dirHeader + n*dirEntry
	dataEntries := idDirs + n*2*singleDir
	section := make([]byte, dataEntries+n*dataEntry)
	le.PutUint16(section[14:], uint16(n))
	for i, r := range resources {
		idDir := idDirs + i*2*singleDir
		langDir := idDir + singleDir
		entry := dataEntries + i*dataEntry
		typeEntry := dirHeader + i*dirEntry
		le.PutUint32(section[typeEntry:], r.kind)
		le.PutUint32(section[typeEntry+4:], uint32(idDir)|directoryBit)
		le.PutUint16(section[idDir+14:], 1)
		le.PutUint32(section[idDir+16:], 1) // resource ID
		le.PutUint32(section[idDir+20:], uint32(langDir)|directoryBit)
		le.PutUint16(section[langDir+14:], 1)
		le.PutUint32(section[langDir+16:], language)
		le.PutUint32(section[langDir+20:], uint32(entry))
		le.PutUint32(section[entry:], uint32(len(section))) // relocated to the resource RVA
		le.PutUint32(section[entry+4:], uint32(len(r.data)))
		section = align4(append(section, r.data...))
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
	for i := range resources {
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
