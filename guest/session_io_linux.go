package main

import (
	"os"
	"time"
)

type guestDeadlineWriter struct {
	file *os.File
}

func (writer guestDeadlineWriter) Write(data []byte) (int, error) {
	err := writer.file.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err != nil {
		return 0, err
	}

	return writer.file.Write(data)
}
