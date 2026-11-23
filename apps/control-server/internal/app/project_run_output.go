package app

import (
	"bufio"
	"bytes"
	"io"
	"unicode/utf8"

	textencoding "golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

type projectRunOutputEncoding int

const (
	projectRunOutputUTF8 projectRunOutputEncoding = iota
	projectRunOutputWindows
	projectRunOutputWSLStderr
)

// A UTF-16LE line can take twice as many bytes as its UTF-8 display text.
// Allow room for a BOM and a partial character at the end of the prefix.
const projectRunOutputPrefixBytes = 2*projectRunLogMaxTextBytes + 8

func readProjectRunOutput(r io.Reader, encoding projectRunOutputEncoding, emit func(text string, clipped bool)) error {
	reader := bufio.NewReader(r)
	var prefix []byte
	previousUTF16 := false
	for {
		fragment, err := reader.ReadSlice('\n')
		hasLine := len(fragment) != 0
		wslStderr := encoding == projectRunOutputWSLStderr
		isUTF16 := wslStderr && (bytes.HasPrefix(fragment, []byte{0xff, 0xfe}) ||
			bytes.HasPrefix(fragment, []byte("w\x00s\x00l\x00:\x00")))
		// For an unmarked diagnostic, require both a UTF-16LE byte pattern
		// and a complete, aligned UTF-16LE newline before decoding.
		maybeUTF16 := wslStderr && hasInterleavedASCII(fragment)
		// A UTF-16LE blank line has no prefix. If the previous line was
		// UTF-16LE, check for the high byte of this line's LF as well.
		blankUTF16Candidate := previousUTF16 && err == nil && len(fragment) == 1
		validUTF16ASCII := maybeUTF16 && !isUTF16
		var trailingBytes [2]byte
		var windowsUTF8 *transform.Writer
		validUTF8 := true
		clipped := false
		offset := 0
	readLine:
		for {
			fragmentOffset := offset
			offset += len(fragment)
			if err == nil {
				fragment = fragment[:len(fragment)-1] // ReadSlice includes LF
			}
			if wslStderr && !isUTF16 {
				if validUTF16ASCII {
					validUTF16ASCII = isUTF16ASCIIFragment(fragment, fragmentOffset)
				}
				// The encoded CR can be split across fragments or lie in
				// the discarded tail. Keep the actual last two bytes.
				switch len(fragment) {
				case 0:
				case 1:
					trailingBytes = [2]byte{trailingBytes[1], fragment[0]}
				default:
					trailingBytes = [2]byte(fragment[len(fragment)-2:])
				}
			}
			// Copy before another read can reuse the reader's buffer.
			keep := min(len(fragment), projectRunOutputPrefixBytes-len(prefix))
			prefix = append(prefix, fragment[:keep]...)
			if encoding == projectRunOutputWindows && keep < len(fragment) && validUTF8 {
				// The discarded tail can disambiguate a prefix that is valid
				// in both UTF-8 and GBK. Validate the full line as we drain it.
				if windowsUTF8 == nil {
					windowsUTF8 = transform.NewWriter(io.Discard, textencoding.UTF8Validator)
					_, validationErr := windowsUTF8.Write(prefix)
					validUTF8 = validationErr == nil
				}
				if validUTF8 {
					_, validationErr := windowsUTF8.Write(fragment[keep:])
					validUTF8 = validationErr == nil
				}
			}
			clipped = clipped || keep < len(fragment)
			switch err {
			case nil:
				utf16NewlineEvidence := maybeUTF16 || blankUTF16Candidate || trailingBytes == [2]byte{'\r', 0}
				if !isUTF16 && (offset%2 == 0 || !utf16NewlineEvidence) {
					break readLine
				}
				if offset%2 == 1 {
					found, readErr := consumeUTF16Newline(reader)
					isUTF16 = isUTF16 || found
					if found || !isUTF16 || readErr != nil {
						err = readErr
						break readLine
					}
				}
				// An LF byte inside another UTF-16LE code unit is content.
				if len(prefix) < projectRunOutputPrefixBytes {
					prefix = append(prefix, '\n')
				} else {
					clipped = true
				}
			case bufio.ErrBufferFull:
			default:
				break readLine
			}
			// Keep draining this line even after the retained prefix is full.
			fragment, err = reader.ReadSlice('\n')
		}
		if wslStderr && !isUTF16 && err == io.EOF && offset%2 == 0 {
			// Without a newline, require either consistent UTF-16LE ASCII
			// throughout the line or an aligned CR on non-UTF-8 text.
			isUTF16 = validUTF16ASCII ||
				trailingBytes == [2]byte{'\r', 0} && !utf8.Valid(trimPartialUTF8Rune(prefix))
		}
		if hasLine {
			switch {
			case isUTF16:
				emit(decodeUTF16LE(bytes.TrimSuffix(prefix, []byte{'\r', 0})), clipped)
			case windowsUTF8 == nil:
				emit(decodeRunOutputLine(bytes.TrimSuffix(prefix, []byte{'\r'}), encoding == projectRunOutputWindows), clipped)
			case validUTF8 && windowsUTF8.Close() == nil:
				emit(string(trimPartialUTF8Rune(prefix)), clipped)
			default:
				emit(string(decodeGBKOutputBytes(prefix)), clipped)
			}
		}
		previousUTF16 = isUTF16
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		prefix = prefix[:0]
	}
}

func hasInterleavedASCII(data []byte) bool {
	return len(data) >= 4 && data[1] == 0 && data[3] == 0 &&
		data[0] >= ' ' && data[0] <= '~' && data[2] >= ' ' && data[2] <= '~'
}

func isUTF16ASCIIFragment(data []byte, offset int) bool {
	for i, b := range data {
		if (offset+i)%2 == 0 && b >= utf8.RuneSelf || (offset+i)%2 != 0 && b != 0 {
			return false
		}
	}
	return true
}

// The LF byte has already been read. Consume the rest of an aligned 0a 00.
func consumeUTF16Newline(reader *bufio.Reader) (bool, error) {
	next, err := reader.ReadByte()
	if err != nil {
		return false, err
	}
	if next == 0 {
		return true, nil
	}
	return false, reader.UnreadByte()
}

// Remove a partial UTF-8 rune at the boundary of an otherwise valid prefix.
func trimPartialUTF8Rune(line []byte) []byte {
	for start := len(line) - 1; start >= max(0, len(line)-utf8.UTFMax); start-- {
		if utf8.RuneStart(line[start]) {
			if !utf8.FullRune(line[start:]) {
				return line[:start]
			}
			break
		}
	}
	return line
}
