package app

import (
	"os"
	"testing"
)

func TestAskForConfirmationReturnsFalseOnEOF(t *testing.T) {
	origStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	_ = w.Close() // immediate EOF
	os.Stdin = r
	defer func() {
		os.Stdin = origStdin
		_ = r.Close()
	}()

	if got := AskForConfirmation("Proceed?"); got {
		t.Fatalf("AskForConfirmation returned true on EOF, want false")
	}
}
