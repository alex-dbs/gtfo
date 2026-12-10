package gtfo

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

var errFakeStop = errors.New("fake redis stopped")

// fakeRedisServer replies to RESP2 commands from a test handler.
type fakeRedisServer struct {
	listener net.Listener
	handle   func(conn net.Conn, args []string) error
	mu       sync.Mutex
	commands [][]string
	conns    []net.Conn
	wg       sync.WaitGroup
}

func startFakeRedis(t *testing.T, handle func(net.Conn, []string) error) *fakeRedisServer {
	t.Helper()
	return startFakeRedisAt(t, "127.0.0.1:0", handle)
}

func startFakeRedisAt(t *testing.T, address string, handle func(net.Conn, []string) error) *fakeRedisServer {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	return newFakeRedisServer(t, listener, handle)
}

func newFakeRedisServer(t *testing.T, listener net.Listener, handle func(net.Conn, []string) error) *fakeRedisServer {
	t.Helper()
	server := &fakeRedisServer{listener: listener, handle: handle}
	server.wg.Add(1)
	go server.accept()
	t.Cleanup(func() {
		_ = listener.Close()
		server.mu.Lock()
		for _, conn := range server.conns {
			_ = conn.Close()
		}
		server.mu.Unlock()
		server.wg.Wait()
	})
	return server
}

func (s *fakeRedisServer) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		s.wg.Add(1)
		go func(conn net.Conn) {
			defer s.wg.Done()
			defer func() { _ = conn.Close() }()
			s.serve(conn)
		}(conn)
	}
}

func (s *fakeRedisServer) serve(conn net.Conn) {
	reader := bufio.NewReader(conn)
	for {
		args, err := fakeCommand(reader)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.commands = append(s.commands, args)
		s.mu.Unlock()
		if err := s.handle(conn, args); err != nil {
			return
		}
	}
}

func (s *fakeRedisServer) seenCommands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	commands := make([][]string, len(s.commands))
	copy(commands, s.commands)
	return commands
}

func (s *fakeRedisServer) address() string {
	return s.listener.Addr().String()
}

func (s *fakeRedisServer) url(database int) string {
	return "redis://" + s.address() + "/" + strconv.Itoa(database)
}

func fakeReply(text string) func(net.Conn, []string) error {
	return func(conn net.Conn, _ []string) error {
		_, err := io.WriteString(conn, text)
		return err
	}
}

func fakeLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return nil, errors.New("fake redis: malformed line")
	}
	return line[:len(line)-2], nil
}

func fakeCommand(reader *bufio.Reader) ([]string, error) {
	head, err := fakeLine(reader)
	if err != nil {
		return nil, err
	}
	if len(head) == 0 || head[0] != '*' {
		return nil, errors.New("fake redis: malformed command")
	}
	count, err := strconv.Atoi(string(head[1:]))
	if err != nil || count < 0 {
		return nil, errors.New("fake redis: malformed command count")
	}

	args := make([]string, count)
	for i := range count {
		sizeLine, err := fakeLine(reader)
		if err != nil {
			return nil, err
		}
		if len(sizeLine) == 0 || sizeLine[0] != '$' {
			return nil, errors.New("fake redis: malformed argument")
		}
		size, err := strconv.Atoi(string(sizeLine[1:]))
		if err != nil || size < 0 {
			return nil, errors.New("fake redis: malformed argument size")
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		if data[size] != '\r' || data[size+1] != '\n' {
			return nil, errors.New("fake redis: malformed argument terminator")
		}
		args[i] = string(data[:size])
	}
	return args, nil
}

func requireCommands(t *testing.T, got, want [][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("commands = %d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Fatalf("command %d = %v, want %v", i, got[i], want[i])
		}
		for j := range want[i] {
			if got[i][j] != want[i][j] {
				t.Fatalf("command %d argument %d = %q, want %q", i, j, got[i][j], want[i][j])
			}
		}
	}
}

func dialTestRedis(t *testing.T, rawURL string) (*redisClient, redisConfig) {
	t.Helper()
	config, err := parseRedisConfig(&RedisConfig{URL: rawURL})
	if err != nil {
		t.Fatal(err)
	}
	client, err := dialRedis(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.close)
	return client, config
}

func TestRedisClientProtocol(t *testing.T) {
	t.Run("startup-commands", func(t *testing.T) {
		server := startFakeRedis(t, fakeReply("+PONG\r\n"))
		config, err := parseRedisConfig(&RedisConfig{URL: "redis://user:pass@" + server.address() + "/7"})
		if err != nil {
			t.Fatal(err)
		}
		client, err := dialRedis(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.close)

		requireCommands(t, server.seenCommands(), [][]string{
			{"AUTH", "user", "pass"},
			{"SELECT", "7"},
			{"PING"},
		})
	})

	t.Run("binary-safe-framing", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			_, err := io.WriteString(conn, "+OK\r\n")
			return err
		})
		client, _ := dialTestRedis(t, server.url(0))

		payload := "key\r\nwith\x00bytes"
		if _, err := client.do("SET", payload, ""); err != nil {
			t.Fatal(err)
		}
		commands := server.seenCommands()
		requireCommands(t, commands[1:], [][]string{{"SET", payload, ""}})
	})

	t.Run("fragmented-reply", func(t *testing.T) {
		first := make(chan struct{})
		proceed := make(chan struct{})
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			if args[0] != "GET" {
				return errFakeStop
			}
			if _, err := io.WriteString(conn, "+O"); err != nil {
				return err
			}
			close(first)
			<-proceed
			_, err := io.WriteString(conn, "K\r\n")
			return err
		})
		client, _ := dialTestRedis(t, server.url(0))

		type outcome struct {
			reply any
			err   error
		}
		results := make(chan outcome, 1)
		go func() {
			reply, err := client.do("GET", "key")
			results <- outcome{reply, err}
		}()

		<-first
		select {
		case result := <-results:
			t.Fatalf("client returned before the reply ended: %+v", result)
		default:
		}
		close(proceed)

		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.reply != "OK" {
			t.Fatalf("reply = %v, want OK", result.reply)
		}
	})

	t.Run("error-reply", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			_, err := io.WriteString(conn, "-ERR boom\r\n")
			return err
		})
		client, _ := dialTestRedis(t, server.url(0))

		_, err := client.do("GET", "key")
		var reply redisError
		if !errors.As(err, &reply) || string(reply) != "ERR boom" {
			t.Fatalf("error = %v, want ERR boom", err)
		}
	})

	t.Run("malformed-reply", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			_, err := io.WriteString(conn, "?junk\r\n")
			return err
		})
		client, _ := dialTestRedis(t, server.url(0))

		if _, err := client.do("GET", "key"); !errors.Is(err, errRedisReply) {
			t.Fatalf("error = %v, want %v", err, errRedisReply)
		}
	})

	t.Run("truncated-reply", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			if _, err := io.WriteString(conn, "$5\r\nab"); err != nil {
				return err
			}
			return errFakeStop
		})
		client, _ := dialTestRedis(t, server.url(0))

		if _, err := client.do("GET", "key"); err == nil {
			t.Fatal("truncated reply was accepted")
		}
	})

	t.Run("noscript-runs-eval", func(t *testing.T) {
		const evalReply = "*4\r\n:0\r\n:0\r\n:0\r\n:2\r\n"
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			var reply string
			switch args[0] {
			case "PING":
				reply = "+PONG\r\n"
			case "EVALSHA":
				reply = "-NOSCRIPT No matching script. Please use EVAL.\r\n"
			case "EVAL":
				reply = evalReply
			default:
				return errFakeStop
			}
			_, err := io.WriteString(conn, reply)
			return err
		})
		client, config := dialTestRedis(t, server.url(0))
		store := &redisStorage{client: client, config: config, sha: redisScanSHA}

		result := store.recordScan(testKey("noscript", 1), 5, time.Minute, time.Hour)
		if result.reject || result.budget != 2 {
			t.Fatalf("result = %+v, want budget 2", result)
		}
		if store.fallback != nil {
			t.Fatal("NOSCRIPT forced the memory fallback")
		}

		commands := server.seenCommands()
		if len(commands) != 3 {
			t.Fatalf("commands = %v, want PING, EVALSHA, EVAL", commands)
		}
		if commands[1][0] != "EVALSHA" || commands[2][0] != "EVAL" {
			t.Fatalf("commands = %v, want EVALSHA then EVAL", commands)
		}
		requireCommands(t, [][]string{commands[2][2:]}, [][]string{commands[1][2:]})
		if commands[2][1] != redisScanScript {
			t.Fatal("EVAL did not send the production script")
		}
	})

	t.Run("failed-write-is-not-replayed", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			_, err := io.WriteString(conn, "-ERR boom\r\n")
			return err
		})
		client, config := dialTestRedis(t, server.url(0))
		store := &redisStorage{client: client, config: config, sha: redisScanSHA}

		result := store.recordScan(testKey("no-replay", 1), 5, time.Minute, time.Hour)
		if result.reject || result.budget != 3 {
			t.Fatalf("result = %+v, want the memory result with budget 3", result)
		}
		if store.fallback == nil {
			t.Fatal("failed write did not switch to memory")
		}

		commands := server.seenCommands()
		evalsha := 0
		for _, command := range commands {
			switch command[0] {
			case "EVALSHA":
				evalsha++
			case "EVAL":
				t.Fatal("failed EVALSHA was replayed with EVAL")
			}
		}
		if evalsha != 1 {
			t.Fatalf("EVALSHA calls = %d, want 1", evalsha)
		}
	})
}

func testTLSConfig(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "redis.test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"redis.test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestRedisClientTLS(t *testing.T) {
	certificate, pool := testTLSConfig(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newFakeRedisServer(t, tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}}), fakeReply("+PONG\r\n"))

	config, err := parseRedisConfig(&RedisConfig{URL: "rediss://" + server.address() + "/0"})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("trusted", func(t *testing.T) {
		client, err := dialRedisTLS(config, &tls.Config{RootCAs: pool, ServerName: "redis.test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.close)
		if _, err := client.do("PING"); err != nil {
			t.Fatalf("PING: %v", err)
		}
	})

	t.Run("untrusted", func(t *testing.T) {
		client, err := dialRedis(config)
		if err == nil {
			client.close()
			t.Fatal("an untrusted certificate was accepted")
		}
	})

	t.Run("wrong-hostname", func(t *testing.T) {
		client, err := dialRedisTLS(config, &tls.Config{RootCAs: pool, ServerName: "wrong.test"})
		if err == nil {
			client.close()
			t.Fatal("a certificate for another hostname was accepted")
		}
	})
}

func TestRedisClientTimeout(t *testing.T) {
	t.Run("setup", func(t *testing.T) {
		release := make(chan struct{})
		server := startFakeRedis(t, func(net.Conn, []string) error {
			<-release
			return nil
		})
		t.Cleanup(func() { close(release) })

		config := redisConfig{addr: server.address(), timeout: 100 * time.Millisecond}
		start := time.Now()
		if _, err := dialRedis(config); err == nil {
			t.Fatal("missing PING reply was accepted")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("setup waited %s, want the configured deadline", elapsed)
		}
	})

	t.Run("operation", func(t *testing.T) {
		release := make(chan struct{})
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := io.WriteString(conn, "+PONG\r\n")
				return err
			}
			<-release
			return nil
		})
		t.Cleanup(func() { close(release) })

		config := redisConfig{addr: server.address(), timeout: 100 * time.Millisecond}
		client, err := dialRedis(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.close)

		start := time.Now()
		if _, err := client.do("PTTL", "key"); err == nil {
			t.Fatal("missing PTTL reply was accepted")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("operation waited %s, want the configured deadline", elapsed)
		}
	})
}
