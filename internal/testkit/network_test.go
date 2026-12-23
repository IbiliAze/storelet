package testkit_test

import (
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IbiliAze/storelet/internal/testkit"
)

func TestTimeOnANetworkPassesOnlyWhileNobodyIsAtWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := testkit.NewNetwork()
		served := make(chan error, 1)
		server := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(time.Hour)
			_, _ = io.WriteString(w, "done")
		})}
		go func() { served <- server.Serve(network) }()
		client := &http.Client{Transport: &http.Transport{DialContext: network.Dial}}

		start := time.Now()
		res, err := client.Get("http://" + network.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		said, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if took := time.Since(start); err != nil || string(said) != "done" || took != time.Hour {
			t.Errorf("%q, %v after %s, want exactly an hour", said, err, took)
		}

		client.CloseIdleConnections()
		_ = server.Close()
		_ = network.Close() // once more, as httptest does
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
		if _, err := network.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept once it is closed: %v", err)
		}
	})
}
