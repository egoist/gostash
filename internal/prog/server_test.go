package prog

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/egoist/gostash/internal/cache"
	"github.com/egoist/gostash/internal/config"
)

func TestServerProtocolRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := cache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Dir:         dir,
		GCEnabled:   true,
		GCFrequency: 0,
	}
	gcTriggered := false
	srv := NewServer(store, cfg)
	srv.triggerGC = func() { gcTriggered = true }

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(inR, outW)
		_ = outW.Close()
	}()

	dec := json.NewDecoder(bufio.NewReader(outR))

	// 1. Capability banner.
	var banner Response
	if err := dec.Decode(&banner); err != nil {
		t.Fatalf("decode banner: %v", err)
	}
	if banner.ID != 0 || len(banner.KnownCommands) != 3 {
		t.Fatalf("unexpected banner: %+v", banner)
	}

	writeReq := func(req Request, body []byte) {
		t.Helper()
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n', '\n')); err != nil {
			t.Fatal(err)
		}
		if len(body) > 0 {
			encoded := `"` + base64.StdEncoding.EncodeToString(body) + `"` + "\n"
			if _, err := inW.Write([]byte(encoded)); err != nil {
				t.Fatal(err)
			}
		}
	}

	actionID := sha256.Sum256([]byte("action-1"))
	payload := []byte("hello compiled go archive")
	outputID := sha256.Sum256(payload)

	// 2. Get -> miss.
	writeReq(Request{ID: 1, Command: CmdGet, ActionID: actionID[:]}, nil)
	var r1 Response
	if err := dec.Decode(&r1); err != nil {
		t.Fatal(err)
	}
	if r1.ID != 1 || !r1.Miss {
		t.Fatalf("expected miss for ID 1, got %+v", r1)
	}

	// 3. Put with body.
	writeReq(Request{
		ID:       2,
		Command:  CmdPut,
		ActionID: actionID[:],
		OutputID: outputID[:],
		BodySize: int64(len(payload)),
	}, payload)
	var r2 Response
	if err := dec.Decode(&r2); err != nil {
		t.Fatal(err)
	}
	if r2.ID != 2 || r2.Err != "" || r2.DiskPath == "" {
		t.Fatalf("unexpected put response: %+v", r2)
	}
	gotBytes, err := os.ReadFile(r2.DiskPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("disk file mismatch: err=%v got=%q", err, gotBytes)
	}

	// 4. Get -> hit.
	writeReq(Request{ID: 3, Command: CmdGet, ActionID: actionID[:]}, nil)
	var r3 Response
	if err := dec.Decode(&r3); err != nil {
		t.Fatal(err)
	}
	if r3.ID != 3 || r3.Miss || r3.DiskPath != r2.DiskPath || r3.Size != int64(len(payload)) {
		t.Fatalf("unexpected get hit: %+v", r3)
	}

	// 5. Put empty body (BodySize == 0).
	emptyAct := sha256.Sum256([]byte("action-empty"))
	emptyOut := sha256.Sum256(nil)
	writeReq(Request{
		ID:       4,
		Command:  CmdPut,
		ActionID: emptyAct[:],
		OutputID: emptyOut[:],
		BodySize: 0,
	}, nil)
	var r4 Response
	if err := dec.Decode(&r4); err != nil {
		t.Fatal(err)
	}
	if r4.ID != 4 || r4.Err != "" || r4.DiskPath == "" {
		t.Fatalf("unexpected empty put response: %+v", r4)
	}

	// 6. Close.
	writeReq(Request{ID: 5, Command: CmdClose}, nil)
	var r5 Response
	if err := dec.Decode(&r5); err != nil {
		t.Fatal(err)
	}
	if r5.ID != 5 || r5.Err != "" {
		t.Fatalf("unexpected close response: %+v", r5)
	}
	_ = inW.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
	if !gcTriggered {
		t.Error("expected background GC to be triggered on close")
	}
}
