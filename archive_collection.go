package log

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/api-go/file"
)

// ArchiveID identifies the dictionary namespace of an archive.
func ArchiveID(path string) (string, error) {
	fp, err := file.Open(dictionaryPath(path))
	if err != nil {
		return "", err
	}
	defer fp.Close()
	var header [24]byte
	if _, err := io.ReadFull(fp, header[:]); err != nil {
		return "", err
	}
	if string(header[:8]) != archiveMagic {
		return "", errors.New("invalid archive identity")
	}
	return hex.EncodeToString(header[8:]), nil
}

// ReadArchiveTransfer reads one complete compressed member and the remaining
// dictionary bytes. The remote decoder validates the dictionary before commit.
func ReadArchiveTransfer(path, id string, offset, dictOffset int64) ([]byte, []byte, error) {
	identity, err := hex.DecodeString(id)
	if err != nil || len(identity) != 16 || offset < 0 || dictOffset < 0 {
		return nil, nil, errors.New("invalid archive cursor")
	}
	fp, err := file.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer fp.Close()
	var header [12 + archiveExtraSize]byte
	if _, err := fp.ReadAt(header[:], offset); err != nil {
		return nil, nil, err
	}
	size := binary.LittleEndian.Uint64(header[36:44])
	if size < uint64(len(header)+8) || size > maxArchiveBlock || string(header[12:20]) != archiveMagic || string(header[20:36]) != string(identity) {
		return nil, nil, errors.New("invalid archive header")
	}
	block := make([]byte, int(size))
	if _, err := fp.ReadAt(block, offset); err != nil {
		return nil, nil, err
	}
	dict, err := file.Open(dictionaryPath(path))
	if err != nil {
		return nil, nil, err
	}
	defer dict.Close()
	info, err := dict.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.Size() < dictOffset || info.Size() > 42<<20 {
		return nil, nil, errors.New("invalid dictionary cursor")
	}
	delta := make([]byte, info.Size()-dictOffset)
	if _, err := io.ReadFull(io.NewSectionReader(dict, dictOffset, int64(len(delta))), delta); err != nil {
		return nil, nil, err
	}
	return block, delta, nil
}

// DecodeArchiveTransfer validates and decodes a single member at offset.
func DecodeArchiveTransfer(path, id string, offset int64, emit func(string) error) (int64, error) {
	d, err := loadDictionary(dictionaryPath(path), false)
	if err != nil {
		return 0, err
	}
	if hex.EncodeToString(d.Identity) != id {
		return 0, errors.New("dictionary identity mismatch")
	}
	info, err := os.Stat(dictionaryPath(path))
	if err != nil {
		return 0, err
	}
	if d.end != info.Size() {
		return 0, io.ErrUnexpectedEOF
	}
	fp, err := file.Open(path)
	if err != nil {
		return 0, err
	}
	defer fp.Close()
	blocks, end, err := scanArchiveFrom(fp, d.Identity, offset)
	if err != nil {
		return 0, err
	}
	if len(blocks) != 1 {
		return 0, errors.New("expected one complete archive block")
	}
	err = readArchiveBlock(fp, blocks[0], d, func(line []byte) error {
		return emit(formatQueryLine(line, QueryOptions{JSON: true}, d.Meta))
	})
	return end, err
}

// RecentArchive visits records newest block first, up to the committed offset.
func RecentArchive(path string, committed int64, blockLimit int, emit func(string) bool) (bool, error) {
	return RecentArchiveFormatted(path, committed, blockLimit, func(line string, _ func() string) bool {
		return emit(line)
	})
}

// RecentArchiveFormatted provides the JSON line and a lazy terminal rendering
// using the schema captured alongside the archive.
func RecentArchiveFormatted(path string, committed int64, blockLimit int, emit func(string, func() string) bool) (bool, error) {
	return RecentArchiveFiltered(path, committed, blockLimit, nil, emit)
}

// RecentArchiveFiltered lets callers skip compressed blocks before decoding
// or end a query at a scan budget. The callback receives offset and byte size.
func RecentArchiveFiltered(path string, committed int64, blockLimit int, block func(int64, int64) (skip, stop bool), emit func(string, func() string) bool) (bool, error) {
	return RecentArchiveWithFields(path, committed, blockLimit, block, func(line string, render func(func(ViewField)) string) bool {
		return emit(line, func() string { return render(nil) })
	})
}

func RecentArchiveWithFields(path string, committed int64, blockLimit int, block func(int64, int64) (skip, stop bool), emit func(string, func(func(ViewField)) string) bool) (bool, error) {
	return RecentArchiveWithPositions(path, committed, blockLimit, block, func(_ int64, _ int, line string, render func(func(ViewField)) string) bool {
		return emit(line, render)
	})
}

// RecentArchiveWithPositions identifies each record by its compressed block and ordinal.
func RecentArchiveWithPositions(path string, committed int64, blockLimit int, block func(int64, int64) (skip, stop bool), emit func(int64, int, string, func(func(ViewField)) string) bool) (bool, error) {

	d, err := loadDictionary(dictionaryPath(path), false)
	if err != nil {
		return false, err
	}
	fp, err := file.Open(path)
	if err != nil {
		return false, err
	}
	defer fp.Close()
	blocks, end, err := scanArchive(fp, d.Identity)
	if err != nil && end < committed {
		return false, err
	}
	for len(blocks) > 0 && blocks[len(blocks)-1].offset+blocks[len(blocks)-1].size > committed {
		blocks = blocks[:len(blocks)-1]
	}
	decoded := 0
	for i := len(blocks) - 1; i >= 0; i-- {
		if block != nil {
			skip, stop := block(blocks[i].offset, blocks[i].size)
			if stop {
				return true, nil
			}
			if skip {
				continue
			}
		}
		if decoded >= blockLimit {
			return true, nil
		}
		decoded++
		var lines [][]byte
		var decodedBytes int
		if err := readArchiveBlock(fp, blocks[i], d, func(line []byte) error {
			decodedBytes += len(line)
			if decodedBytes > 64<<20 {
				return errSearchBlockLimit
			}
			lines = append(lines, line)
			return nil
		}); err != nil {
			if errors.Is(err, errSearchBlockLimit) {
				return true, nil
			}
			return false, err
		}
		for j := len(lines) - 1; j >= 0; j-- {
			line := lines[j]
			if !emit(blocks[i].offset, j, formatQueryLine(line, QueryOptions{JSON: true}, d.Meta), func(mark func(ViewField)) string {
				return formatQueryLineMarked(line, QueryOptions{Color: true}, d.Meta, mark)
			}) {
				return false, nil
			}
		}
	}
	return false, nil
}

var errSearchBlockLimit = errors.New("expanded archive block exceeds search limit")

// VisitArchiveBlock reads one committed member at its physical offset. Rows
// are numbered from zero. A nil formatter is never needed for indexing.
func VisitArchiveBlock(path string, offset, committed int64, emit func(int, string, func(func(ViewField)) string) error) (int64, error) {
	d, err := loadDictionary(dictionaryPath(path), false)
	if err != nil {
		return 0, err
	}
	fp, err := file.Open(path)
	if err != nil {
		return 0, err
	}
	defer fp.Close()
	var h [12 + archiveExtraSize]byte
	if offset < 0 || committed-offset < int64(len(h)) {
		return 0, io.ErrUnexpectedEOF
	}
	if _, err := fp.ReadAt(h[:], offset); err != nil {
		return 0, err
	}
	size := int64(binary.LittleEndian.Uint64(h[36:44]))
	rows := binary.LittleEndian.Uint32(h[44:48])
	if !bytes.Equal(h[:4], []byte{31, 139, 8, 4}) || binary.LittleEndian.Uint16(h[10:12]) != archiveExtraSize || string(h[12:20]) != archiveMagic || !bytes.Equal(h[20:36], d.Identity) || size < int64(len(h)+8) || size > maxArchiveBlock || size > committed-offset || rows == 0 {
		return 0, errors.New("invalid archive block")
	}
	row := 0
	err = readArchiveBlock(fp, archiveBlock{offset: offset, size: size, lines: rows}, d, func(line []byte) error {
		err := emit(row, formatQueryLine(line, QueryOptions{JSON: true}, d.Meta), func(mark func(ViewField)) string {
			return formatQueryLineMarked(line, QueryOptions{Color: true}, d.Meta, mark)
		})
		row++
		return err
	})
	return offset + size, err
}
