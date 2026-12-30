//go:build !windows

package main

import (
	"io"
	"os"

	"github.com/muesli/cancelreader"
)

// forwardKeys передаёт нажатия в w, пока не вызвана stop.
func forwardKeys(w io.Writer) (stop func(), err error) {
	keys, err := cancelreader.NewReader(os.Stdin)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(w, keys)
	}()
	return func() {
		if keys.Cancel() {
			<-done
		}
		keys.Close()
	}, nil
}
