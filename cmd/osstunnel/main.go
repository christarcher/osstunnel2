package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"osstunnel/internal/objectstore"
	"osstunnel/internal/tunnel"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: osstunnel keygen | check | server | client; use COMMAND -h for flags")
	}
	mode := os.Args[1]
	if mode == "keygen" {
		if len(os.Args) != 2 {
			return errors.New("keygen takes no arguments")
		}
		uuid, err := tunnel.GenerateUUID()
		if err != nil {
			return err
		}
		fmt.Println(uuid)
		return nil
	}
	if mode != "client" && mode != "server" && mode != "check" {
		return fmt.Errorf("unknown command %q", mode)
	}
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	bucket := flags.String("bucket", "", "full bucket URL, e.g. https://bucket.oss-cn-hangzhou.aliyuncs.com")
	front := flags.String("front", "", "TLS front hostname[:port]; HTTP Host stays the bucket hostname")
	connect := flags.String("connect", "", "optional TCP host:port override; TLS SNI and HTTP Host stay unchanged")
	uuid := flags.String("uuid", os.Getenv("OSSTUNNEL_UUID"), "required shared UUID v4; defaults to OSSTUNNEL_UUID; one unique UUID per pair")
	cfg := tunnel.DefaultConfig()
	flags.DurationVar(&cfg.Poll, "poll", cfg.Poll, "minimum polling interval; backs off to 250ms when idle")
	flags.DurationVar(&cfg.PeerTimeout, "peer-timeout", cfg.PeerTimeout, "disconnect after this long without an incoming packet")
	listen := "127.0.0.1:8080"
	if mode == "client" {
		flags.StringVar(&listen, "listen", listen, "local HTTP proxy listen address")
		flags.IntVar(&cfg.Parallel, "parallel", cfg.Parallel, "in-flight batches per direction (1..32)")
		flags.IntVar(&cfg.BatchSize, "batch-size", cfg.BatchSize, "maximum plaintext batch size in bytes")
	}
	if mode != "check" {
		flags.DurationVar(&cfg.Flush, "flush", cfg.Flush, "flush partially filled batches after this interval")
	}
	if err := flags.Parse(os.Args[2:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *bucket == "" {
		return errors.New("bucket is required")
	}
	key, err := tunnel.KeyFromUUID(*uuid)
	if err != nil {
		return fmt.Errorf("set OSSTUNNEL_UUID or -uuid to the UUID v4 produced by keygen: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	s, err := objectstore.New(*bucket, *front, *connect, key)
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	namespace := tunnel.Namespace(key)
	if mode == "check" {
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := tunnel.Check(checkCtx, s, namespace); err != nil {
			return err
		}
		fmt.Println("OK: anonymous PUT/HEAD/GET/DELETE, encryption and selected TLS route")
		return nil
	}
	if mode == "server" {
		log.Print("waiting for client")
		previous := ""
		for ctx.Err() == nil {
			root, accepted, err := tunnel.Accept(ctx, s, namespace, previous, cfg)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			previous = root
			log.Printf("client connected; parallel=%d batch-size=%d", accepted.Parallel, accepted.BatchSize)
			p := tunnel.NewPeer(ctx, true)
			err = p.Run(s, root, accepted)
			tunnel.Cleanup(s, root)
			if ctx.Err() == nil {
				log.Printf("session ended: %v; waiting for client", err)
			}
		}
		return nil
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	handshakeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	root, err := tunnel.Handshake(handshakeCtx, s, namespace, cfg)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("handshake failed (check bucket, uuid and server): %w", err)
	}
	defer tunnel.Cleanup(s, root)
	p := tunnel.NewPeer(ctx, false)
	handler, closeIdle := tunnel.NewProxy(p)
	defer closeIdle()
	proxy := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10}
	linkResult, proxyResult := make(chan error, 1), make(chan error, 1)
	go func() { linkResult <- p.Run(s, root, cfg) }()
	go func() { proxyResult <- proxy.Serve(listener) }()
	log.Printf("HTTP proxy listening on %s", listener.Addr())
	select {
	case err = <-linkResult:
		proxy.Close()
		<-proxyResult
	case err = <-proxyResult:
		p.Close(err)
		<-linkResult
	case <-ctx.Done():
		p.Close(ctx.Err())
		proxy.Close()
		<-linkResult
		<-proxyResult
		return nil
	}
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
