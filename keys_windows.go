package main

import (
	"io"
	"os"
	"unicode/utf16"

	"github.com/erikgeiser/coninput"
	"golang.org/x/sys/windows"
)

// forwardKeys читает события консоли только когда они есть, поэтому
// горутина не застревает в чтении и stop дожидается её завершения.
func forwardKeys(w io.Writer) (stop func(), err error) {
	console := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(console, &mode); err != nil {
		return nil, err
	}
	// стрелки и F-клавиши приходят как escape-последовательности
	if err := windows.SetConsoleMode(console, mode|windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
		return nil, err
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var high rune // первая половина суррогатной пары
		for {
			select {
			case <-quit:
				return
			default:
			}
			if state, err := windows.WaitForSingleObject(console, 30); err != nil || state != windows.WAIT_OBJECT_0 {
				continue
			}
			records, err := coninput.ReadNConsoleInputs(console, 64)
			if err != nil {
				return
			}
			var out []rune
			for _, record := range records {
				key, ok := record.Unwrap().(coninput.KeyEventRecord)
				if !ok || !key.KeyDown || key.Char == 0 {
					continue
				}
				switch {
				case high != 0:
					out, high = append(out, utf16.DecodeRune(high, key.Char)), 0
				case utf16.IsSurrogate(key.Char):
					high = key.Char
				default:
					out = append(out, key.Char)
				}
			}
			if len(out) > 0 {
				if _, err := w.Write([]byte(string(out))); err != nil {
					return
				}
			}
		}
	}()
	return func() { close(quit); <-done }, nil
}
