//go:build ignore

// Run generate-desktop-icons.ps1 to render the SVG and package the results.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"os"
	"path/filepath"
)

const rasterSize = 1024

var le = binary.LittleEndian

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: generate-desktop-icons <rendered PNG directory> <desktop directory>")
	}
	if err := generate(os.Args[1], os.Args[2]); err != nil {
		log.Fatal(err)
	}
}

func generate(inputDir, desktopDir string) error {
	assetsDir := filepath.Join(desktopDir, "assets")
	type outputFile struct {
		path string
		data []byte
	}
	var outputs []outputFile
	for _, name := range []string{"app.png", "tray-ok.png", "tray-warn.png", "tray-paused.png"} {
		inputPath := filepath.Join(inputDir, name)
		input, err := os.ReadFile(inputPath)
		if err != nil {
			return err
		}
		raster, err := png.Decode(bytes.NewReader(input))
		if err != nil {
			return fmt.Errorf("decode %s: %w", inputPath, err)
		}
		if raster.Bounds().Size() != image.Pt(rasterSize, rasterSize) {
			return fmt.Errorf("%s must be %d×%d", inputPath, rasterSize, rasterSize)
		}
		size := 64
		if name == "app.png" {
			size = 256
		}
		icon := areaResize(raster, size)
		payload, err := encodePNG(icon)
		if err != nil {
			return err
		}
		outputs = append(outputs, outputFile{filepath.Join(assetsDir, name), payload})
		if name == "app.png" {
			ico, syso, err := windowsIcons(icon, payload)
			if err != nil {
				return err
			}
			outputs = append(outputs,
				outputFile{filepath.Join(assetsDir, "app.ico"), ico},
				outputFile{filepath.Join(desktopDir, "rsrc_windows_amd64.syso"), syso},
			)
		}
	}
	for _, output := range outputs {
		if err := os.WriteFile(output.path, output.data, 0o644); err != nil {
			return err
		}
		fmt.Printf("Generated %s (%d bytes)\n", output.path, len(output.data))
	}
	return nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var data bytes.Buffer
	err := png.Encode(&data, img)
	return data.Bytes(), err
}

// areaResize downsamples a square image. Integer overlap weights also cover
// fractional source pixels, for example when scaling 256 to 24 or 48.
func areaResize(src image.Image, size int) *image.NRGBA {
	bounds := src.Bounds()
	width := bounds.Dx()
	area := uint64(width * width)
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		y0, y1 := y*width, (y+1)*width
		for x := range size {
			x0, x1 := x*width, (x+1)*width
			var red, green, blue, alpha uint64
			for sy := y0 / size; sy*size < y1; sy++ {
				yOverlap := min(y1, (sy+1)*size) - max(y0, sy*size)
				for sx := x0 / size; sx*size < x1; sx++ {
					xOverlap := min(x1, (sx+1)*size) - max(x0, sx*size)
					pixel := color.NRGBAModel.Convert(src.At(bounds.Min.X+sx, bounds.Min.Y+sy)).(color.NRGBA)
					// Premultiply before averaging so clear source pixels cannot darken the edge.
					weightedAlpha := uint64(xOverlap*yOverlap) * uint64(pixel.A)
					red += uint64(pixel.R) * weightedAlpha
					green += uint64(pixel.G) * weightedAlpha
					blue += uint64(pixel.B) * weightedAlpha
					alpha += weightedAlpha
				}
			}
			opacity := (alpha + area/2) / area
			if opacity > 0 {
				dst.SetNRGBA(x, y, color.NRGBA{
					R: uint8((red + alpha/2) / alpha),
					G: uint8((green + alpha/2) / alpha),
					B: uint8((blue + alpha/2) / alpha),
					A: uint8(opacity),
				})
			}
		}
	}
	return dst
}

func windowsIcons(app *image.NRGBA, appPNG []byte) (ico, syso []byte, err error) {
	sizes := [...]int{16, 24, 32, 48, 64, 128, 256}
	root := []byte{0, 0, 1, 0, byte(len(sizes)), 0} // reserved, icon type, image count
	ico, group := bytes.Clone(root), bytes.Clone(root)
	offset := 6 + 16*len(sizes)
	var images [][]byte
	for index, size := range sizes {
		payload := appPNG
		if size < app.Bounds().Dx() {
			payload, err = encodePNG(areaResize(app, size))
			if err != nil {
				return nil, nil, err
			}
		}
		images = append(images, payload)
		dimension := byte(size) // ICO encodes 256 as zero.
		entry := []byte{dimension, dimension, 0, 0, 1, 0, 32, 0}
		entry = le.AppendUint32(entry, uint32(len(payload)))
		ico = le.AppendUint32(append(ico, entry...), uint32(offset))
		group = le.AppendUint16(append(group, entry...), uint16(index+1))
		offset += len(payload)
	}
	for _, payload := range images {
		ico = append(ico, payload...)
	}
	section, relocations := iconResourceSection(images, group)
	return ico, resourceObject(section, relocations), nil
}

func iconResourceSection(images [][]byte, group []byte) ([]byte, []uint32) {
	const directoryFlag = 0x80000000
	var section []byte
	var relocations []uint32
	addDirectory := func(count int) int {
		at := len(section)
		section = append(section, make([]byte, 16+8*count)...)
		le.PutUint16(section[at+14:], uint16(count))
		return at
	}
	link := func(directory, index int, id, target uint32) {
		entry := directory + 16 + 8*index
		le.PutUint32(section[entry:], id)
		le.PutUint32(section[entry+4:], target)
	}
	types := []struct {
		id       uint32
		payloads [][]byte
	}{
		{3, images},           // RT_ICON
		{14, [][]byte{group}}, // RT_GROUP_ICON
	}
	root := addDirectory(len(types))
	var payloads [][]byte
	for index, resource := range types {
		ids := addDirectory(len(resource.payloads))
		link(root, index, resource.id, uint32(ids)|directoryFlag)
		for i, payload := range resource.payloads {
			language := addDirectory(1)
			link(ids, i, uint32(i+1), uint32(language)|directoryFlag)
			entry := len(section)
			section = append(section, make([]byte, 16)...)
			link(language, 0, 0, uint32(entry)) // LANG_NEUTRAL
			le.PutUint32(section[entry+4:], uint32(len(payload)))
			relocations = append(relocations, uint32(entry))
			payloads = append(payloads, payload)
		}
	}
	for index, payload := range payloads {
		section = append(section, make([]byte, (4-len(section)%4)%4)...)
		le.PutUint32(section[relocations[index]:], uint32(len(section)))
		section = append(section, payload...)
	}
	section = append(section, make([]byte, (4-len(section)%4)%4)...)
	return section, relocations
}

func resourceObject(section []byte, relocations []uint32) []byte {
	const fileHeaderSize, sectionHeaderSize = 20, 40
	const machineAMD64, addr32NB = 0x8664, 0x0003
	const resourceFlags = 0x40000040 // initialized data, readable
	const sectionName = ".rsrc"
	rawAt := fileHeaderSize + sectionHeaderSize
	relocAt := rawAt + len(section)
	symbolAt := relocAt + 10*len(relocations)
	object := make([]byte, rawAt)
	fileHeader, sectionHeader := object[:fileHeaderSize], object[fileHeaderSize:]
	le.PutUint16(fileHeader[0:], machineAMD64)
	le.PutUint16(fileHeader[2:], 1) // NumberOfSections
	le.PutUint32(fileHeader[8:], uint32(symbolAt))
	le.PutUint32(fileHeader[12:], 1) // NumberOfSymbols
	copy(sectionHeader, sectionName)
	le.PutUint32(sectionHeader[16:], uint32(len(section)))
	le.PutUint32(sectionHeader[20:], uint32(rawAt))
	le.PutUint32(sectionHeader[24:], uint32(relocAt))
	le.PutUint16(sectionHeader[32:], uint16(len(relocations)))
	le.PutUint32(sectionHeader[36:], resourceFlags)
	object = append(object, section...)
	// The linker adds the .rsrc RVA to each data entry using the section symbol.
	for _, entry := range relocations {
		object = le.AppendUint32(object, entry)
		object = le.AppendUint32(object, 0) // symbol table index
		object = le.AppendUint16(object, addr32NB)
	}
	symbol := make([]byte, 18)
	copy(symbol, sectionName)
	le.PutUint16(symbol[12:], 1) // SectionNumber
	symbol[16] = 3               // IMAGE_SYM_CLASS_STATIC
	object = append(object, symbol...)
	return le.AppendUint32(object, 4) // empty COFF string table
}
