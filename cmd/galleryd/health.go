package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

// runHealth asks the server on this machine whether it is ready. The container
// uses it, since its image has no other program that can make a request.
func runHealth(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("unexpected health argument %q", args[0])
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	address, err := healthAddress(cfg.ListenAddress)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+address+"/api/v1/health/ready", nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("the server does not answer: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		return fmt.Errorf("the server is not ready (%d): %s", response.StatusCode, body)
	}
	return nil
}

// healthAddress is where this machine reaches a server that listens at listen.
func healthAddress(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}
