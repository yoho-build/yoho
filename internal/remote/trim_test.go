package remote

import (
	"context"
	"testing"
)

func TestLocalOutputUsesTrimOutput(t *testing.T) {
	var host Local
	got, err := host.Output(context.Background(), Cmd{Script: "printf 'hello\\n\\n'"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "hello" || got != TrimOutput("hello\n\n") {
		t.Fatalf("%q", got)
	}
}
