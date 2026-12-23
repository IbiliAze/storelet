package testkit

import (
	"context"
	"net"
	"sync"
)

// Network joins clients and a server without sockets, for tests in a bubble of
// testing/synctest. Time passes there once everybody waits, which nobody does at
// a socket. Nothing is held on the way either: what is written has been read.
type Network struct {
	conns chan net.Conn
	close func()
}

func NewNetwork() *Network {
	conns := make(chan net.Conn)
	return &Network{conns: conns, close: sync.OnceFunc(func() { close(conns) })}
}

func (n *Network) Dial(context.Context, string, string) (net.Conn, error) {
	ours, theirs := net.Pipe()
	n.conns <- theirs
	return ours, nil
}

func (n *Network) Accept() (net.Conn, error) {
	c, ok := <-n.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (n *Network) Close() error {
	n.close()
	return nil
}

func (n *Network) Addr() net.Addr { return &net.UnixAddr{Name: "network.test", Net: "pipe"} }
