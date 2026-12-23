package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// outbound is the client that backends share.
func outbound() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// All of a server's calls go to one or two addresses, and Go would keep only
	// two connections to each.
	t.MaxIdleConnsPerHost = t.MaxIdleConns
	// HTTP/2 would put all requests on one connection, where an upload that is
	// stuck can use up what the others may send.
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.DialContext = impatiently(t.DialContext)
	return &http.Client{Transport: t, CheckRedirect: sameMethod}
}

// sameMethod follows no redirect that would turn one request into another. Go
// sends a redirected PUT on as a GET, and the answer to that would look like
// that of an upload that worked.
func sameMethod(next *http.Request, via []*http.Request) error {
	if next.Method != via[0].Method || len(via) > 5 {
		return http.ErrUseLastResponse
	}
	return nil
}

// impatient is a connection that gives up on a provider that stands still. Go
// limits how long connecting may take. It would wait for ever for a provider
// that stops taking an upload, which holds the memory for it, and for one that
// does not answer, or stops in the middle of its answer.
type impatient struct{ net.Conn }

type dialer = func(ctx context.Context, network, address string) (net.Conn, error)

func impatiently(dial dialer) dialer {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return impatient{c}, nil
	}
}

func (c impatient) Write(p []byte) (int, error) {
	// Go waits for the answer from the first byte that it sends, so that wait has
	// to start again with every one.
	now := time.Now()
	if err := errors.Join(c.SetWriteDeadline(now.Add(takenWithin)), c.SetReadDeadline(now.Add(answerWithin))); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func (c impatient) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(answerWithin)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}
