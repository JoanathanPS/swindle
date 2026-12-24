package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const maxLine = 8 << 20

// ReadSSE reads "data:" events until [DONE]. A stream that ends without it was cut off.
func ReadSSE(r io.Reader, onChunk func(json.RawMessage) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		data, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if string(data) == "[DONE]" {
			return nil
		}
		if err := onChunk(bytes.Clone(data)); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return errors.New("the stream ended early")
}
