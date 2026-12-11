package share

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/mdns"
)

// The API a room serves to nearby rooms (internal/web/share.go):
//
//	GET  /share/api/info                    Info
//	POST /share/api/pair/start   PairStart  {"until"}
//	POST /share/api/pair         PairStart+code -> {"token"}
//	GET  /share/api/offer        (token)    Offer
//	GET  /share/api/presentations/{id} (token) a presentation bundle (.zip)
//	GET  /share/api/pictures/{key}     (token) an idle screen picture
//
// The token goes in "Authorization: Bearer". Errors are {"error": "..."}.

// Info is what a room says about itself.
type Info struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Shared  bool   `json:"shared"`
}

// PairRequest asks a room for a code, then sends it back with Code.
type PairRequest struct {
	Room
	Code string `json:"code,omitempty"`
}

// Offer is what a paired room may copy.
type Offer struct {
	Presentations []OfferedPresentation `json:"presentations"`
	Settings      []OfferedGroup        `json:"settings"`
}

// OfferedPresentation is one presentation; Ready is false until all its
// pictures and videos are downloaded.
type OfferedPresentation struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Slides int    `json:"slides"`
	Ready  bool   `json:"ready"`
}

// OfferedGroup is one settings group and its values.
type OfferedGroup struct {
	ID     string                     `json:"id"`
	Label  string                     `json:"label"`
	Values map[string]json.RawMessage `json:"values"`
}

// ErrUnreachable: the room didn't answer.
var ErrUnreachable = errors.New("the room didn't answer")

// Client talks to nearby rooms.
type Client struct {
	HTTP *http.Client
}

func (c *Client) http() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// RemoteError is a refusal from the other room, in its words.
type RemoteError struct {
	Status int
	Msg    string
}

func (e *RemoteError) Error() string { return e.Msg }

func (c *Client) do(ctx context.Context, method, addr, path, token string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	resp, err := c.open(ctx, method, addr, path, token, rd)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return nil
}

// open sends a request; non-2xx answers become RemoteError.
func (c *Client) open(ctx context.Context, method, addr, path, token string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return nil, &RemoteError{Status: resp.StatusCode, Msg: e.Error}
	}
	return resp, nil
}

// Info asks the room at addr (host:port) who it is.
func (c *Client) Info(ctx context.Context, addr string) (Info, error) {
	var in Info
	err := c.do(ctx, "GET", addr, "/share/api/info", "", nil, &in)
	return in, err
}

// StartPair asks the room at addr to show a code for me.
func (c *Client) StartPair(ctx context.Context, addr string, me Room) error {
	return c.do(ctx, "POST", addr, "/share/api/pair/start", "", PairRequest{Room: me}, &struct{}{})
}

// Pair sends the code and returns the token.
func (c *Client) Pair(ctx context.Context, addr string, me Room, code string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := c.do(ctx, "POST", addr, "/share/api/pair", "", PairRequest{Room: me, Code: code}, &out)
	if err == nil && out.Token == "" {
		err = ErrUnreachable
	}
	return out.Token, err
}

// Offer lists what the source room may give.
func (c *Client) Offer(ctx context.Context, src Source) (Offer, error) {
	var o Offer
	err := c.do(ctx, "GET", src.Addr, "/share/api/offer", src.Token, nil, &o)
	return o, err
}

// Presentation opens a presentation bundle from the source room.
func (c *Client) Presentation(ctx context.Context, src Source, id string) (io.ReadCloser, error) {
	resp, err := c.open(ctx, "GET", src.Addr, "/share/api/presentations/"+id, src.Token, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Picture opens an idle screen picture (by its setting's key).
func (c *Client) Picture(ctx context.Context, src Source, key string) (io.ReadCloser, error) {
	resp, err := c.open(ctx, "GET", src.Addr, "/share/api/pictures/"+key, src.Token, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Nearby is a room found on the network.
type Nearby struct {
	Info
	Addr string // host:port
	Host string
}

// Browse finds rooms over mDNS and asks each who it is. Rooms that don't
// answer are left out, and so is the room with id self.
func (c *Client) Browse(ctx context.Context, self string, wait time.Duration) ([]Nearby, error) {
	found, err := mdns.Browse(ctx, Service, wait)
	if err != nil {
		return nil, err
	}
	var (
		mu  sync.Mutex
		out []Nearby
		wg  sync.WaitGroup
	)
	seen := map[string]bool{}
	for _, f := range found {
		if f.Addr == "" || f.Port == 0 {
			continue
		}
		addr := net.JoinHostPort(f.Addr, strconv.Itoa(f.Port))
		if seen[addr] {
			continue
		}
		seen[addr] = true
		wg.Add(1)
		go func(f mdns.Instance, addr string) {
			defer wg.Done()
			ictx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			in, err := c.Info(ictx, addr)
			if err != nil || in.ID == "" || in.ID == self {
				return
			}
			mu.Lock()
			out = append(out, Nearby{Info: in, Addr: addr, Host: strings.TrimSuffix(f.Host, ".")})
			mu.Unlock()
		}(f, addr)
	}
	wg.Wait()
	// One entry per room (a room with two addresses answers twice).
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	byID := map[string]bool{}
	uniq := out[:0]
	for _, n := range out {
		if !byID[n.ID] {
			byID[n.ID] = true
			uniq = append(uniq, n)
		}
	}
	sort.Slice(uniq, func(i, j int) bool { return strings.ToLower(uniq[i].Name) < strings.ToLower(uniq[j].Name) })
	return uniq, nil
}
