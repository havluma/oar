package oar

import (
	"context"
	"encoding/json"
	"testing"
)

// Forget leaves a turn of one prompt and one answer with no call out of the restored history, the
// messages before it byte for byte as they were; a turn that called a tool stays.
func TestForgetLastTurn(t *testing.T) {
	path := File(t.TempDir(), "c")
	m := &fakeModel{steps: []Response{says("first"), says("·"), calls("", "t1", "bash", map[string]string{"command": "echo hi"}), says("done")}}
	l := &loop{Model: m, ModelID: "m", Log: &Log{Path: path}, Tools: Tools(Guard{Root: t.TempDir()}, nil, nil)}
	run := func(prompt string) []byte {
		if _, err := l.turn(context.Background(), prompt, nil, nil); err != nil {
			t.Fatal(err)
		}
		msgs, _, _, err := Restore(path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(msgs)
		return b
	}
	before := run("one")
	run("two")
	if err := Forget(path); err != nil {
		t.Fatal(err)
	}
	msgs, _, _, _ := Restore(path)
	if after, _ := json.Marshal(msgs); string(after) != string(before) {
		t.Errorf("forgot an empty turn:\n%s\nwant\n%s", after, before)
	}
	kept := run("three")
	if err := Forget(path); err != nil {
		t.Fatal(err)
	}
	if msgs, _, _, _ := Restore(path); len(msgs) != 6 {
		t.Errorf("a turn with a tool call was forgotten: %d messages\n%s", len(msgs), kept)
	}
}
