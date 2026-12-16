package jiami

import (
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	texttemplate "text/template"
	"time"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/config"
	"github.com/fumin/jiami/util"
	"github.com/pkg/errors"
)

func ProxyTopup(ctx context.Context, s *Server, in api.ProxyTopupIn) (out Session, err error) {
	method, received, err := s.payment.Received(ctx, string(in.Method), in.PaymentTx, in.Signature)
	if err != nil {
		return out, errors.Wrap(err, "")
	}
	var pricePerByte int64
	switch method {
	case api.MethodXMR:
		pricePerByte = api.ProxyPriceXMRPicoPerByte
	case api.MethodETH:
		pricePerByte = api.ProxyPriceETHWeiPerByte
	default:
		return out, errors.Errorf("unsupported payment method \"%s\"", method)
	}
	paidBytes := new(big.Int).Quo(received, big.NewInt(pricePerByte))
	usageLimit := paidBytes.Int64()

	newSession := false
	sessionID := in.SessionID
	if sessionID == "" {
		newSession = true
		sessionID = util.RandStr()
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, errors.Wrap(err, "")
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "INSERT INTO payment (method, tx, service, serviceID) VALUES (?, ?, ?, ?)", in.Method, in.PaymentTx, serviceProxy, sessionID); err != nil {
		return out, errors.Wrap(err, "")
	}
	if newSession {
		if _, err := tx.ExecContext(ctx, "INSERT INTO proxy_session (id, usageLimit, usage, createAt) VALUES (?, ?, ?, ?)", sessionID, usageLimit, 0, time.Now().Unix()); err != nil {
			return out, errors.Wrap(err, "")
		}
	} else {
		if _, err := tx.ExecContext(ctx, "UPDATE proxy_session SET usageLimit=usageLimit+? WHERE id=?", usageLimit, sessionID); err != nil {
			return out, errors.Wrap(err, "")
		}
	}
	if err := tx.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM proxy_session WHERE id=?", sessionID).Scan(&out.ID, &out.UsageLimit, &out.Usage); err != nil {
		return out, errors.Wrap(err, "")
	}

	if err := tx.Commit(); err != nil {
		return out, errors.Wrap(err, "")
	}

	return
}

func ProxyUsage(ctx context.Context, s *Server, in api.ProxyUsageIn) (out Session, err error) {
	if err := s.DB.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM proxy_session WHERE id=?", in.SessionID).Scan(&out.ID, &out.UsageLimit, &out.Usage); err != nil {
		return out, errors.Wrap(err, "")
	}
	return
}

func ProxyHTTP(s *Server, w http.ResponseWriter, r *http.Request) {
	ss, err := getProxySession(s, w, r)
	if err != nil {
		return
	}

	noProxyTransport := http.DefaultTransport.(*http.Transport).Clone()
	noProxyTransport.Proxy = nil
	noProxyTransport.DialContext = s.proxyDialer.DialContext
	rp := &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) {},
		Transport: noProxyTransport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}

	// Guard against stalling upstreams.
	ctx, cancel := context.WithTimeout(r.Context(), s.Server.WriteTimeout)
	defer cancel()
	r = r.WithContext(ctx)

	n := new(atomic.Int64)
	// Ensure usage is recorded, even if rp.ServeHTTP panics.
	// rp.ServeHTTP panics with http.ErrAbortHandler when its reads and
	// writes fail, such as when usage limit is reached.
	defer func() { addUsage(s, ss.ID, n.Load()) }()

	limit := ss.UsageLimit - ss.Usage
	r.Body = &countReader{r: r.Body, n: n, limit: limit}
	cw := &countWriter{w: w, n: n, limit: limit}
	rp.ServeHTTP(cw, r)
}

func Proxy(s *Server, w http.ResponseWriter, r *http.Request) {
	ss, err := getProxySession(s, w, r)
	if err != nil {
		return
	}

	target, err := s.proxyDialer.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, "cannot reach "+r.Host, http.StatusBadGateway)
		return
	}
	defer target.Close()

	// Begin proxy by taking over connection.
	conn, client, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "hijacking not supported", http.StatusBadRequest)
		return
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(idleTimeout)); err != nil {
		return
	}
	// Notify client we are ready.
	if _, err := client.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := client.Flush(); err != nil {
		return
	}

	limit := ss.UsageLimit - ss.Usage
	n := new(atomic.Int64)
	connClose := new(bool)
	connMutex := new(sync.Mutex)
	c := make(chan error)
	go func() {
		cr := &countReader{
			r: io.NopCloser(client),
			n: n, limit: limit,
			conn: conn, connClose: connClose, connMutex: connMutex,
		}
		_, err := io.Copy(target, cr)
		c <- err
	}()
	go func() {
		cr := &countReader{
			r: target,
			n: n, limit: limit,
			conn: conn, connClose: connClose, connMutex: connMutex,
		}
		_, err := io.Copy(client, cr)
		c <- err
	}()
	<-c
	target.Close()
	connMutex.Lock()
	*connClose = true
	conn.SetDeadline(time.Now())
	connMutex.Unlock()
	<-c

	addUsage(s, ss.ID, n.Load())
}

//go:embed tmpl/proxydoc/proxydoc.html
var proxyDocHTML string
var proxyDocTmpl = template.Must(commonTmpl().Parse(proxyDocHTML))

//go:embed tmpl/proxydoc/proxydoc.md
var proxyDocMD string
var proxyDocMDTmpl = texttemplate.Must(texttemplate.New("proxydoc.md").Parse(proxyDocMD))

func ProxyDoc(s *Server, w http.ResponseWriter, r *http.Request) {
	body, err := renderMarkdown(proxyDocMDTmpl, struct{ Scheme, Host, Onion string }{Scheme: getScheme(r.Host), Host: r.Host, Onion: config.Onion})
	if err != nil {
		http.Error(w, fmt.Sprintf("%+v", err), http.StatusInternalServerError)
		return
	}

	page := struct {
		Common pageCommon
		Body   template.HTML
	}{
		Common: getPageCommon(s, r),
		Body:   body,
	}
	proxyDocTmpl.Execute(w, page)
}

func getProxySession(s *Server, w http.ResponseWriter, r *http.Request) (Session, error) {
	// Read request for session ID.
	ar := &http.Request{Header: http.Header{"Authorization": r.Header.Values("Proxy-Authorization")}}
	sessionID, _, _ := ar.BasicAuth()
	if sessionID == "" {
		w.Header().Set("Proxy-Authenticate", `Basic realm="please_enter_your_sessionID_as_username_and_leave_password_blank"`)
		const msg = "proxy authentication required, please provide the session ID as the username"
		http.Error(w, msg, http.StatusProxyAuthRequired)
		return Session{}, errors.New(msg)
	}

	// Get session by ID from database.
	var ss Session
	var err error
	if strings.HasPrefix(sessionID, voucherPrefix) {
		ss, err = s.vouchers.get(sessionID)
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		err = s.DB.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM proxy_session WHERE id=?", sessionID).Scan(&ss.ID, &ss.UsageLimit, &ss.Usage)
	}
	if err != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="payment_required"`)
		http.Error(w, "payment required", http.StatusProxyAuthRequired)
		return Session{}, errors.Wrap(err, "")
	}

	// Check usage limits.
	// A session with no bytes left cannot do anything useful, so reject it
	// here rather than open a connection that is cut off immediately.
	if ss.Usage >= ss.UsageLimit {
		w.Header().Set("Proxy-Authenticate", `Basic realm="payment_required_usage_exceeds_limit_please_top_up"`)
		msg := fmt.Sprintf("payment required, usage %d exceeds limit %d bytes, please top up", ss.Usage, ss.UsageLimit)
		http.Error(w, msg, http.StatusProxyAuthRequired)
		return Session{}, errors.New(msg)
	}
	return ss, nil
}

func addUsage(s *Server, sessionID string, usage int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var err error
	if strings.HasPrefix(sessionID, voucherPrefix) {
		s.vouchers.use(sessionID, usage)
	} else {
		_, err = s.DB.ExecContext(ctx, "UPDATE proxy_session SET usage=usage+? WHERE id=?", usage, sessionID)
	}
	if err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

// idleTimeout is a var rather than a const, so that tests can shorten it.
var idleTimeout = 90 * time.Second

var errUsageLimitReached = errors.New("usage limit reached, please top up")

type countReader struct {
	r     io.ReadCloser
	n     *atomic.Int64
	limit int64

	conn      net.Conn
	connClose *bool
	connMutex *sync.Mutex
}

func (c *countReader) Read(p []byte) (int, error) {
	rem := c.limit - c.n.Load()
	if rem <= 0 {
		return 0, errUsageLimitReached
	}
	buf := p[:min(rem, int64(len(p)))]

	n, err := c.r.Read(buf)
	c.n.Add(int64(n))

	if n > 0 && c.conn != nil {
		c.connMutex.Lock()
		if !*c.connClose {
			c.conn.SetDeadline(time.Now().Add(idleTimeout))
		}
		c.connMutex.Unlock()
	}
	return n, err
}

func (c *countReader) Close() error { return c.r.Close() }

type countWriter struct {
	w     http.ResponseWriter
	n     *atomic.Int64
	limit int64

	conn      net.Conn
	connClose *bool
	connMutex *sync.Mutex
}

func (c *countWriter) Header() http.Header { return c.w.Header() }

func (c *countWriter) WriteHeader(code int) { c.w.WriteHeader(code) }

func (c *countWriter) Write(p []byte) (int, error) {
	rem := c.limit - c.n.Load()
	if rem <= 0 {
		return 0, errUsageLimitReached
	}
	buf := p[:min(rem, int64(len(p)))]

	n, err := c.w.Write(buf)
	c.n.Add(int64(n))

	if n > 0 && c.conn != nil {
		c.connMutex.Lock()
		if !*c.connClose {
			c.conn.SetDeadline(time.Now().Add(idleTimeout))
		}
		c.connMutex.Unlock()
	}
	if err == nil && n < len(p) {
		return n, errUsageLimitReached
	}
	return n, err
}

func (c *countWriter) Flush() { http.NewResponseController(c.w).Flush() }
