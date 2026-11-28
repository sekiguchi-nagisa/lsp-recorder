package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

func Print(reader io.Reader, writer io.Writer) error {
	scanner := bufio.NewScanner(reader)
	buf := make([]byte, 1024*16)
	scanner.Buffer(buf, 1024*1024*64)
	for scanner.Scan() {
		line := scanner.Text()
		logRecord := LogData{}
		err := json.Unmarshal([]byte(line), &logRecord)
		if err != nil {
			// a line that is not a record (e.g. an old text log) must not abort printing
			if _, writeErr := fmt.Fprintln(writer, line); writeErr != nil {
				return writeErr
			}
			continue
		}
		_, err = fmt.Fprintln(writer, logRecord.String())
		if err != nil {
			return err
		}
	}
	return scanner.Err()
}
