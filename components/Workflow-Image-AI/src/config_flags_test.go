package main

import (
	"flag"
	"testing"
)

func TestIsFlagPassed(t *testing.T) {
	flags := flag.NewFlagSet("config", flag.ContinueOnError)
	flags.Float64("clip1", 95, "")

	if err := flags.Parse([]string{"--clip1", "99"}); err != nil {
		t.Fatal(err)
	}
	if !isFlagPassed(flags, "clip1") {
		t.Fatal("expected clip1 to be recognized as explicitly passed")
	}
	if isFlagPassed(flags, "clip0") {
		t.Fatal("did not expect clip0 to be recognized as passed")
	}
}
