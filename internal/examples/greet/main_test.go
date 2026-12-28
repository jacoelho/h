package main

import (
	"errors"
	"testing"
)

func TestGreet(t *testing.T) {
	if got, err := greet(t.Context(), "Ada"); err != nil || got.Message != "hello, Ada" {
		t.Fatalf("greeting %+v, %v", got, err)
	}
	if _, err := greet(t.Context(), "nobody"); !errors.Is(err, ErrUnknownName) {
		t.Fatalf("unknown name error %v", err)
	}
}
