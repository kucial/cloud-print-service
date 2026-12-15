package agentapi

import (
	"bytes"
	"testing"
)

func TestSpoolFramesRejectReplayTamperingAndOversize(t *testing.T) {
	key := SpoolKey("token", "printer")
	var buf bytes.Buffer
	agent, err := greet(&buf, key, true)
	if err != nil {
		t.Fatal(err)
	}
	server, err := greet(&buf, key, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = server.WriteFrame("job", []byte("document")); err != nil {
		t.Fatal(err)
	}
	frame := bytes.Clone(buf.Bytes())
	if _, err = agent.ReadFrame("job", 7); err == nil {
		t.Fatal("length limit ignored")
	}
	buf.Reset()
	buf.Write(frame)
	if _, err = agent.ReadFrame("result", 8); err == nil {
		t.Fatal("job accepted as acknowledgement")
	}
	buf.Write(frame)
	buf.Bytes()[len(frame)-1] ^= 1
	if _, err = agent.ReadFrame("job", 8); err == nil {
		t.Fatal("tampered frame accepted")
	}
	next, err := greet(&buf, key, true)
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	buf.Write(frame)
	if _, err = next.ReadFrame("job", 8); err == nil {
		t.Fatal("replayed frame accepted")
	}
}
