package gtfo

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"time"
)

// redisError is an error reply from the server.
type redisError string

func (e redisError) Error() string { return string(e) }

const (
	maxBulkSize  = 64 << 20
	maxArraySize = 1 << 20
)

var errRedisReply = errors.New("redis: malformed reply")

// redisClient speaks RESP2 over one TCP connection. Callers serialize access.
type redisClient struct {
	conn    net.Conn
	reader  *bufio.Reader
	writer  *bufio.Writer
	timeout time.Duration
}

// dialRedis connects, authenticates, selects the database, and pings within one deadline.
func dialRedis(config redisConfig) (*redisClient, error) {
	return dialRedisTLS(config, nil)
}

// dialRedisTLS accepts an optional TLS configuration for tests. Production callers pass nil.
func dialRedisTLS(config redisConfig, tlsConfig *tls.Config) (*redisClient, error) {
	dialer := &net.Dialer{Timeout: config.timeout}
	var (
		conn net.Conn
		err  error
	)
	if config.tls {
		if tlsConfig == nil {
			tlsConfig = &tls.Config{}
		} else {
			tlsConfig = tlsConfig.Clone()
		}
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", config.addr, tlsConfig)
	} else {
		conn, err = dialer.Dial("tcp", config.addr)
	}
	if err != nil {
		return nil, err
	}

	client := &redisClient{
		conn:    conn,
		reader:  bufio.NewReader(conn),
		writer:  bufio.NewWriter(conn),
		timeout: config.timeout,
	}
	if err := conn.SetDeadline(time.Now().Add(config.timeout)); err != nil {
		_ = conn.Close()
		return nil, err
	}

	if config.auth {
		args := []string{"AUTH", config.password}
		if config.username != "" {
			args = []string{"AUTH", config.username, config.password}
		}
		if _, err := client.setup(args); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if config.database != 0 {
		if _, err := client.setup([]string{"SELECT", strconv.FormatInt(config.database, 10)}); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if _, err := client.setup([]string{"PING"}); err != nil {
		_ = conn.Close()
		return nil, err
	}

	return client, nil
}

func (c *redisClient) close() {
	_ = c.conn.Close()
}

// setup runs one command under the deadline already set by the caller.
func (c *redisClient) setup(args []string) (any, error) {
	if err := c.send(args...); err != nil {
		return nil, err
	}
	return c.receive()
}

// do refreshes the deadline and runs one command.
func (c *redisClient) do(args ...string) (any, error) {
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
	}
	if err := c.send(args...); err != nil {
		return nil, err
	}
	return c.receive()
}

func (c *redisClient) send(args ...string) error {
	frame := make([]byte, 0, 32)
	frame = append(frame, '*')
	frame = strconv.AppendInt(frame, int64(len(args)), 10)
	frame = append(frame, '\r', '\n')
	if _, err := c.writer.Write(frame); err != nil {
		return err
	}

	for _, arg := range args {
		frame = frame[:0]
		frame = append(frame, '$')
		frame = strconv.AppendInt(frame, int64(len(arg)), 10)
		frame = append(frame, '\r', '\n')
		if _, err := c.writer.Write(frame); err != nil {
			return err
		}
		if _, err := c.writer.WriteString(arg); err != nil {
			return err
		}
		if _, err := c.writer.WriteString("\r\n"); err != nil {
			return err
		}
	}

	return c.writer.Flush()
}

func (c *redisClient) receive() (any, error) {
	line, err := c.readLine()
	if err != nil {
		return nil, err
	}
	if len(line) == 0 {
		return nil, errRedisReply
	}

	switch line[0] {
	case '+':
		return string(line[1:]), nil
	case '-':
		return nil, redisError(line[1:])
	case ':':
		return parseRedisInt(line[1:])
	case '$':
		return c.receiveBulk(line[1:])
	case '*':
		return c.receiveArray(line[1:])
	default:
		return nil, errRedisReply
	}
}

func (c *redisClient) readLine() ([]byte, error) {
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return nil, errRedisReply
	}
	return line[:len(line)-2], nil
}

func parseRedisInt(value []byte) (int64, error) {
	number, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		return 0, errRedisReply
	}
	return number, nil
}

func (c *redisClient) receiveBulk(length []byte) (any, error) {
	size, err := parseRedisInt(length)
	if err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, nil
	}
	if size > maxBulkSize {
		return nil, errRedisReply
	}

	data := make([]byte, size)
	if _, err := io.ReadFull(c.reader, data); err != nil {
		return nil, err
	}
	if err := c.readCRLF(); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *redisClient) receiveArray(length []byte) (any, error) {
	size, err := parseRedisInt(length)
	if err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, nil
	}
	if size > maxArraySize {
		return nil, errRedisReply
	}

	items := make([]any, 0, size)
	for i := int64(0); i < size; i++ {
		item, err := c.receive()
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func (c *redisClient) readCRLF() error {
	var terminator [2]byte
	if _, err := io.ReadFull(c.reader, terminator[:]); err != nil {
		return err
	}
	if terminator != [2]byte{'\r', '\n'} {
		return errRedisReply
	}
	return nil
}
