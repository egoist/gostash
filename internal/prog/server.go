package prog

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/egoist/gostash/internal/cache"
	"github.com/egoist/gostash/internal/config"
)

// Cmd matches Go's cmd/go/internal/cacheprog.Cmd.
type Cmd string

const (
	CmdGet   Cmd = "get"
	CmdPut   Cmd = "put"
	CmdClose Cmd = "close"
)

// Request matches Go's cmd/go/internal/cacheprog.Request wire format.
type Request struct {
	ID       int64  `json:"ID"`
	Command  Cmd    `json:"Command"`
	ActionID []byte `json:"ActionID,omitempty"`
	OutputID []byte `json:"OutputID,omitempty"`
	BodySize int64  `json:"BodySize,omitempty"`
}

// Response matches Go's cmd/go/internal/cacheprog.Response wire format.
type Response struct {
	ID            int64      `json:"ID"`
	Err           string     `json:"Err,omitempty"`
	KnownCommands []Cmd      `json:"KnownCommands,omitempty"`
	Miss          bool       `json:"Miss,omitempty"`
	OutputID      []byte     `json:"OutputID,omitempty"`
	Size          int64      `json:"Size,omitempty"`
	Time          *time.Time `json:"Time,omitempty"`
	DiskPath      string     `json:"DiskPath,omitempty"`
}

// Server serves the GOCACHEPROG JSON protocol backed by a cache.Store.
type Server struct {
	store     *cache.Store
	cfg       *config.Config
	triggerGC func()
}

// NewServer creates a GOCACHEPROG server using store and cfg.
func NewServer(store *cache.Store, cfg *config.Config) *Server {
	return &Server{
		store:     store,
		cfg:       cfg,
		triggerGC: spawnBackgroundGC,
	}
}

// Serve runs the GOCACHEPROG protocol loop over r (stdin) and w (stdout).
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 64*1024)
	bw := bufio.NewWriterSize(w, 64*1024)
	var writeMu sync.Mutex

	send := func(resp *Response) error {
		data, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := bw.Write(data); err != nil {
			return err
		}
		return bw.Flush()
	}

	// Advertise supported commands immediately on startup (ID == 0).
	if err := send(&Response{
		ID:            0,
		KnownCommands: []Cmd{CmdGet, CmdPut, CmdClose},
	}); err != nil {
		return fmt.Errorf("write capability banner: %w", err)
	}

	var wg sync.WaitGroup
	// Bound concurrent get goroutines to avoid fd exhaustion on huge builds.
	sem := make(chan struct{}, 32)

	for {
		line, err := readNonEmptyLine(br)
		if err != nil {
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			wg.Wait()
			return fmt.Errorf("decode cacheprog request: %w", err)
		}

		switch req.Command {
		case CmdGet:
			sem <- struct{}{}
			wg.Add(1)
			go func(req Request) {
				defer func() {
					<-sem
					wg.Done()
				}()
				entry, err := s.store.Get(req.ActionID)
				if err != nil {
					_ = send(&Response{ID: req.ID, Err: err.Error()})
					return
				}
				if entry == nil {
					_ = send(&Response{ID: req.ID, Miss: true})
					return
				}
				t := entry.Time
				_ = send(&Response{
					ID:       req.ID,
					OutputID: entry.OutputID,
					Size:     entry.Size,
					Time:     &t,
					DiskPath: entry.DiskPath,
				})
			}(req)

		case CmdPut:
			var diskPath string
			var putErr error
			if req.BodySize > 0 {
				qr, err := newQuotedStringReader(br)
				if err != nil {
					putErr = err
				} else {
					b64 := base64.NewDecoder(base64.StdEncoding, qr)
					diskPath, putErr = s.store.Put(req.ActionID, req.OutputID, b64, req.BodySize)
					// Always drain through the closing quote so stdin stays aligned.
					if derr := qr.drain(); derr != nil && putErr == nil {
						putErr = derr
					}
				}
			} else {
				diskPath, putErr = s.store.Put(req.ActionID, req.OutputID, nil, 0)
			}
			if putErr != nil {
				if err := send(&Response{ID: req.ID, Err: putErr.Error()}); err != nil {
					wg.Wait()
					return err
				}
			} else {
				if err := send(&Response{ID: req.ID, DiskPath: diskPath}); err != nil {
					wg.Wait()
					return err
				}
			}

		case CmdClose:
			wg.Wait()
			if s.cfg != nil && s.cfg.GCEnabled && s.store.NeedsGC(s.cfg.GCFrequency) && s.triggerGC != nil {
				s.triggerGC()
			}
			return send(&Response{ID: req.ID})

		default:
			if err := send(&Response{
				ID:  req.ID,
				Err: fmt.Sprintf("unsupported command %q", req.Command),
			}); err != nil {
				wg.Wait()
				return err
			}
		}
	}
}

func readNonEmptyLine(br *bufio.Reader) ([]byte, error) {
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			return trimmed, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// quotedStringReader streams the contents inside a JSON string literal `"..."`
// directly from a bufio.Reader without buffering the entire payload in memory.
type quotedStringReader struct {
	br   *bufio.Reader
	done bool
}

func newQuotedStringReader(br *bufio.Reader) (*quotedStringReader, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("read body string opening quote: %w", err)
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			return &quotedStringReader{br: br}, nil
		default:
			return nil, fmt.Errorf("expected '\"' starting base64 body, got %q", b)
		}
	}
}

func (q *quotedStringReader) Read(p []byte) (int, error) {
	if q.done {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		b, err := q.br.ReadByte()
		if err != nil {
			return n, err
		}
		if b == '"' {
			q.done = true
			if n == 0 {
				return 0, io.EOF
			}
			return n, nil
		}
		if b == '\\' {
			// Handle escaped slashes (\/) if a non-Go encoder ever emits them.
			next, err := q.br.ReadByte()
			if err != nil {
				return n, err
			}
			p[n] = next
			n++
			continue
		}
		p[n] = b
		n++
	}
	return n, nil
}

func (q *quotedStringReader) drain() error {
	if q.done {
		return nil
	}
	_, err := io.Copy(io.Discard, q)
	return err
}
