package proxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	fcgiVersion1     uint8  = 1
	fcgiBeginRequest uint8  = 1
	fcgiEndRequest   uint8  = 3
	fcgiParams       uint8  = 4
	fcgiStdin        uint8  = 5
	fcgiStdout       uint8  = 6
	fcgiStderr       uint8  = 7
	fcgiResponder    uint16 = 1
	fcgiMaxPayload          = 65535
)

// ServeFastCGI forwards an HTTP request to a PHP-FPM daemon over its UNIX domain socket.
func ServeFastCGI(
	w http.ResponseWriter,
	r *http.Request,
	socketPath string,
	docRoot string,
	scriptFilename string,
	scriptName string,
) error {
	conn, err := net.DialTimeout("unix", socketPath, 3*time.Second)
	if err != nil {
		return fmt.Errorf("dial PHP-FPM socket %s: %w", socketPath, err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(65 * time.Second))

	const reqID uint16 = 1

	beginBody := make([]byte, 8)
	binary.BigEndian.PutUint16(beginBody[0:2], fcgiResponder)
	beginBody[2] = 0
	if err := writeFCGIRecord(conn, fcgiBeginRequest, reqID, beginBody); err != nil {
		return fmt.Errorf("write FCGI_BEGIN_REQUEST: %w", err)
	}

	params := buildCGIParams(r, docRoot, scriptFilename, scriptName)
	encodedParams := encodeNameValuePairs(params)
	if err := writeFCGIStream(conn, fcgiParams, reqID, encodedParams); err != nil {
		return fmt.Errorf("write FCGI_PARAMS: %w", err)
	}

	var bodyBytes []byte
	if r.Body != nil {
		defer r.Body.Close()
		var readErr error
		bodyBytes, readErr = io.ReadAll(io.LimitReader(r.Body, 64*1024*1024))
		if readErr != nil {
			return fmt.Errorf("read HTTP request body: %w", readErr)
		}
	}
	if err := writeFCGIStream(conn, fcgiStdin, reqID, bodyBytes); err != nil {
		return fmt.Errorf("write FCGI_STDIN: %w", err)
	}

	var stdoutBuf bytes.Buffer
	headerBuf := make([]byte, 8)

	for {
		if _, err := io.ReadFull(conn, headerBuf); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("read FastCGI record header: %w", err)
		}

		recType := headerBuf[1]
		contentLen := binary.BigEndian.Uint16(headerBuf[4:6])
		paddingLen := headerBuf[6]

		var payload []byte
		if contentLen > 0 {
			payload = make([]byte, contentLen)
			if _, err := io.ReadFull(conn, payload); err != nil {
				return fmt.Errorf("read FastCGI payload: %w", err)
			}
		}

		if paddingLen > 0 {
			if _, err := io.CopyN(io.Discard, conn, int64(paddingLen)); err != nil {
				return fmt.Errorf("discard FastCGI padding: %w", err)
			}
		}

		switch recType {
		case fcgiStdout:
			stdoutBuf.Write(payload)
		case fcgiStderr:
			// Worker stderr is captured by PHP-FPM error_log when catch_workers_output = yes.
		case fcgiEndRequest:
			writeCGIResponseToHTTP(w, stdoutBuf.Bytes())
			return nil
		}
	}

	writeCGIResponseToHTTP(w, stdoutBuf.Bytes())
	return nil
}

func buildCGIParams(r *http.Request, docRoot, scriptFilename, scriptName string) map[string]string {
	serverName := stripHostPort(r.Host)
	if serverName == "" {
		serverName = "localhost"
	}

	serverPort := "80"
	if r.TLS != nil {
		serverPort = "443"
	}
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		serverPort = port
	}

	remoteAddr, remotePort, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteAddr = "127.0.0.1"
		remotePort = "0"
	}

	params := map[string]string{
		"GATEWAY_INTERFACE": "CGI/1.1",
		"SERVER_SOFTWARE":   "Sentra/1.0.0",
		"SERVER_PROTOCOL":   r.Proto,
		"REQUEST_METHOD":    r.Method,
		"REQUEST_URI":       r.URL.RequestURI(),
		"QUERY_STRING":      r.URL.RawQuery,
		"SCRIPT_FILENAME":   scriptFilename,
		"SCRIPT_NAME":       scriptName,
		"DOCUMENT_ROOT":     docRoot,
		"SERVER_ADDR":       "127.0.0.1",
		"SERVER_NAME":       serverName,
		"SERVER_PORT":       serverPort,
		"REMOTE_ADDR":       remoteAddr,
		"REMOTE_PORT":       remotePort,
		"REDIRECT_STATUS":   "200",
	}

	if r.TLS != nil {
		params["HTTPS"] = "on"
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		params["CONTENT_TYPE"] = ct
	}
	if r.ContentLength >= 0 {
		params["CONTENT_LENGTH"] = strconv.FormatInt(r.ContentLength, 10)
	}

	for key, values := range r.Header {
		upper := strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
		if upper == "CONTENT_TYPE" || upper == "CONTENT_LENGTH" {
			continue
		}
		params["HTTP_"+upper] = strings.Join(values, ", ")
	}

	return params
}

func encodeNameValuePairs(pairs map[string]string) []byte {
	var buf bytes.Buffer
	for k, v := range pairs {
		writeFCGILength(&buf, len(k))
		writeFCGILength(&buf, len(v))
		buf.WriteString(k)
		buf.WriteString(v)
	}
	return buf.Bytes()
}

func writeFCGILength(buf *bytes.Buffer, length int) {
	if length < 128 {
		buf.WriteByte(byte(length))
		return
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(length)|0x80000000)
	buf.Write(b[:])
}

func writeFCGIStream(w io.Writer, recType uint8, reqID uint16, data []byte) error {
	for offset := 0; offset < len(data); offset += fcgiMaxPayload {
		end := offset + fcgiMaxPayload
		if end > len(data) {
			end = len(data)
		}
		if err := writeFCGIRecord(w, recType, reqID, data[offset:end]); err != nil {
			return err
		}
	}
	return writeFCGIRecord(w, recType, reqID, nil)
}

func writeFCGIRecord(w io.Writer, recType uint8, reqID uint16, content []byte) error {
	contentLen := len(content)
	paddingLen := (8 - (contentLen % 8)) % 8

	var header [8]byte
	header[0] = fcgiVersion1
	header[1] = recType
	binary.BigEndian.PutUint16(header[2:4], reqID)
	binary.BigEndian.PutUint16(header[4:6], uint16(contentLen))
	header[6] = uint8(paddingLen)
	header[7] = 0

	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	if contentLen > 0 {
		if _, err := w.Write(content); err != nil {
			return err
		}
	}
	if paddingLen > 0 {
		var pad [8]byte
		if _, err := w.Write(pad[:paddingLen]); err != nil {
			return err
		}
	}
	return nil
}

func writeCGIResponseToHTTP(w http.ResponseWriter, raw []byte) {
	sepLen := 4
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	if idx < 0 {
		idx = bytes.Index(raw, []byte("\n\n"))
		sepLen = 2
	}

	if idx < 0 {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}

	headerSection := string(raw[:idx])
	body := raw[idx+sepLen:]
	statusCode := http.StatusOK

	lines := strings.Split(strings.ReplaceAll(headerSection, "\r\n", "\n"), "\n")
	for _, line := range lines {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])

		if strings.EqualFold(key, "Status") {
			fields := strings.Fields(val)
			if len(fields) > 0 {
				if parsed, err := strconv.Atoi(fields[0]); err == nil && parsed >= 100 && parsed <= 599 {
					statusCode = parsed
				}
			}
			continue
		}

		w.Header().Add(key, val)
	}

	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}

	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
}

func stripHostPort(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(strings.TrimSpace(host))
	}
	return strings.ToLower(strings.TrimSpace(hostport))
}