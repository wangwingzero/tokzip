package socks5

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

func AcceptClientProxy(c net.Conn, br *bufio.Reader) (host string, port int, isSOCKS bool, err error) {
	b, err := br.Peek(1)
	if err != nil {
		return "", 0, false, err
	}
	if b[0] == 0x05 {
		h, p, err := acceptSOCKS5(c, br)
		return h, p, true, err
	}
	h, p, err := acceptHTTPConnect(c, br)
	return h, p, false, err
}

func acceptHTTPConnect(c net.Conn, br *bufio.Reader) (string, int, error) {
	req, err := http.ReadRequest(br)
	if err != nil {
		return "", 0, err
	}
	if req.Method != http.MethodConnect {
		return "", 0, fmt.Errorf("expected CONNECT, got %s", req.Method)
	}
	host, portStr, err := net.SplitHostPort(req.Host)
	if err != nil {
		host = req.Host
		portStr = "443"
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func acceptSOCKS5(c net.Conn, br *bufio.Reader) (string, int, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return "", 0, err
	}
	if hdr[0] != 0x05 {
		return "", 0, errors.New("not socks5")
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return "", 0, err
	}
	if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
		return "", 0, err
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil {
		return "", 0, err
	}
	if req[1] != 0x01 {
		return "", 0, fmt.Errorf("unsupported socks5 cmd %d", req[1])
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(br, ip); err != nil {
			return "", 0, err
		}
		host = net.IP(ip).String()
	case 0x03:
		lb, err := br.ReadByte()
		if err != nil {
			return "", 0, err
		}
		dom := make([]byte, int(lb))
		if _, err := io.ReadFull(br, dom); err != nil {
			return "", 0, err
		}
		host = string(dom)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(br, ip); err != nil {
			return "", 0, err
		}
		host = net.IP(ip).String()
	default:
		return "", 0, fmt.Errorf("unknown atyp %d", req[3])
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return "", 0, err
	}
	port := int(binary.BigEndian.Uint16(pb))
	_, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	return host, port, err
}

func Dial(ctx context.Context, proxyAddr, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}
	stopClose := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
	err = handshake(conn, host, port)
	stopClose()
	if ctxErr := dialCtx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func handshake(conn net.Conn, host string, port int) error {
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		return fmt.Errorf("socks5 auth rejected: %v", resp)
	}
	var buf bytes.Buffer
	buf.Write([]byte{0x05, 0x01, 0x00})
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			buf.WriteByte(0x01)
			buf.Write(ip4)
		} else {
			buf.WriteByte(0x04)
			buf.Write(ip.To16())
		}
	} else {
		if len(host) > 255 {
			return errors.New("hostname too long")
		}
		buf.WriteByte(0x03)
		buf.WriteByte(byte(len(host)))
		buf.WriteString(host)
	}
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	buf.Write(pb[:])
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return err
	}
	rep := make([]byte, 4)
	if _, err := io.ReadFull(conn, rep); err != nil {
		return err
	}
	if rep[1] != 0x00 {
		return fmt.Errorf("socks5 connect error code=%d", rep[1])
	}
	var err error
	switch rep[3] {
	case 0x01:
		_, err = io.ReadFull(conn, make([]byte, 6))
	case 0x03:
		lb := make([]byte, 1)
		if _, err = io.ReadFull(conn, lb); err == nil {
			_, err = io.ReadFull(conn, make([]byte, int(lb[0])+2))
		}
	case 0x04:
		_, err = io.ReadFull(conn, make([]byte, 18))
	}
	return err
}

func PeekClientHelloBytes(br *bufio.Reader) ([]byte, error) {
	hdr, err := br.Peek(5)
	if err != nil {
		return nil, err
	}
	if hdr[0] != 0x16 {
		return nil, nil
	}
	recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
	if recLen > 16384 {
		recLen = 16384
	}
	full, err := br.Peek(5 + recLen)
	if err != nil {
		n := br.Buffered()
		if n > 0 {
			b, _ := br.Peek(n)
			cp := make([]byte, len(b))
			copy(cp, b)
			_, _ = br.Discard(len(b))
			return cp, nil
		}
		return nil, err
	}
	cp := make([]byte, len(full))
	copy(cp, full)
	_, _ = br.Discard(len(full))
	return cp, nil
}

func ExtractSNI(record []byte) string {
	if len(record) < 9 || record[0] != 0x16 {
		return ""
	}
	p := record[5:]
	if len(p) < 4 || p[0] != 0x01 {
		return ""
	}
	p = p[4:]
	if len(p) < 34 {
		return ""
	}
	p = p[34:]
	if len(p) < 1 {
		return ""
	}
	sidLen := int(p[0])
	if len(p) < 1+sidLen+2 {
		return ""
	}
	p = p[1+sidLen:]
	csLen := int(binary.BigEndian.Uint16(p[:2]))
	if len(p) < 2+csLen+1 {
		return ""
	}
	p = p[2+csLen:]
	compLen := int(p[0])
	if len(p) < 1+compLen+2 {
		return ""
	}
	p = p[1+compLen:]
	extLen := int(binary.BigEndian.Uint16(p[:2]))
	p = p[2:]
	if len(p) > extLen {
		p = p[:extLen]
	}
	for len(p) >= 4 {
		et := binary.BigEndian.Uint16(p[:2])
		el := int(binary.BigEndian.Uint16(p[2:4]))
		p = p[4:]
		if len(p) < el {
			break
		}
		if et == 0x0000 && el >= 5 {
			ext := p[:el]
			listLen := int(binary.BigEndian.Uint16(ext[:2]))
			if listLen+2 <= len(ext) && ext[2] == 0x00 {
				nl := int(binary.BigEndian.Uint16(ext[3:5]))
				if 5+nl <= len(ext) {
					return string(ext[5 : 5+nl])
				}
			}
		}
		p = p[el:]
	}
	return ""
}
