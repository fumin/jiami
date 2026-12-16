package jiami

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/auth"
	"github.com/fumin/jiami/config"
	"github.com/fumin/jiami/util/gvisor"
	"github.com/fumin/jiami/util/jsonrpc"
	"github.com/fumin/jiami/util/payment"
	"github.com/fumin/jiami/util/publicdialer"
	"github.com/pkg/errors"
	"github.com/tailscale/sqlite"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
)

const (
	serviceProxy = "p"
	serviceVM    = "v"

	cookieNameVMID = "vmid"

	PathVMSetID     = "/VMSetID"
	PathVMLoginPage = "/VMLoginPage"
	PathVMLogin     = "/VMLogin"
	PathVMDoc       = "/VMDoc"
	PathProxyDoc    = "/ProxyDoc"
)

const schema = `
CREATE TABLE IF NOT EXISTS payment (
	method TEXT NOT NULL,
	tx TEXT NOT NULL,
	service TEXT NOT NULL,
	serviceID TEXT NOT NULL,
	PRIMARY KEY (method, tx)
) STRICT;

CREATE TABLE IF NOT EXISTS proxy_session (
	id TEXT PRIMARY KEY,
	usageLimit INTEGER NOT NULL,
	usage INTEGER NOT NULL,
	createAt INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS vm (
	id TEXT PRIMARY KEY,
	usageLimit INTEGER NOT NULL,
	usage INTEGER NOT NULL,
	createAt INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS old_vm (
	id TEXT PRIMARY KEY,
	usageLimit INTEGER NOT NULL,
	usage INTEGER NOT NULL,
	createAt INTEGER NOT NULL
) STRICT;
`

//go:embed static
var staticFS embed.FS

type Server struct {
	C       config.Config
	Root    *os.Root
	DB      *sql.DB
	payment *payment.Processor

	auth        *auth.Authorizer
	vms         *vmNanny
	proxyDialer net.Dialer
	vouchers    *voucherDealer

	ServeMux *http.ServeMux
	Server   http.Server
}

func NewServer(ctx context.Context, cfg config.Config) (*Server, error) {
	s := &Server{C: cfg}

	// Setup data folder.
	if err := os.MkdirAll(s.C.Root, 0700); err != nil {
		return nil, errors.Wrap(err, "")
	}
	var err error
	s.Root, err = os.OpenRoot(s.C.Root)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	s.DB, err = openDB(ctx, s.C.DB)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	s.payment, err = payment.NewProcessor(ctx, s.C.XMR, s.C.ETH, s.C.ETHAddr)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	// Miscellaneous.
	s.auth = auth.NewAuthorizer()
	s.vouchers = newVoucherDealer()
	s.proxyDialer = publicdialer.NewPublicDialer()
	vmDir := filepath.Join(s.C.Root, "vm")
	vmCfg := gvisor.DefaultConfig(s.C.VMRoot)
	vmCfg.MemoryMax = s.C.VMRam
	s.vms, err = newVMNanny(ctx, vmDir, s.DB, vmCfg, s.C.VMUsageGranularity, s.C.VMKillOnClose)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	// Setup HTTP server.
	s.ServeMux = http.NewServeMux()
	s.Server.Addr = s.C.Addr
	s.Server.ReadHeaderTimeout = 10 * time.Second
	s.Server.ReadTimeout = 30 * time.Second
	s.Server.WriteTimeout = 30 * time.Second
	s.Server.IdleTimeout = 30 * time.Second
	s.Server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect:
			Proxy(s, w, r)
		case r.URL.IsAbs():
			ProxyHTTP(s, w, r)
		default:
			s.ServeMux.ServeHTTP(w, r)
		}
	})
	handleAdmin(s)
	s.ServeMux.Handle("/static/", http.FileServer(http.FS(staticFS)))
	s.ServeMux.HandleFunc("/pgp.txt", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, staticFS, "static/pgp.txt")
	})
	methods := map[string]jsonrpc.MethodParams{
		"ProxyTopup": m(s, ProxyTopup, api.ProxyTopupIn{}),
		"ProxyUsage": m(s, ProxyUsage, api.ProxyUsageIn{}),
		"VMTopup":    m(s, VMTopup, api.VMTopupIn{}),
		"VMInfo":     m(s, VMInfo, api.VMInfoIn{}),
	}
	s.ServeMux.HandleFunc("/json_rpc", jsonrpc.NewHandler(methods, nil))
	handleFunc(s, PathVMSetID, VMSetID)
	handleFunc(s, PathVMLoginPage, VMLoginPage)
	handleFunc(s, PathVMLogin, VMLogin)
	handleFunc(s, PathVMDoc, VMDoc)
	handleFunc(s, PathProxyDoc, ProxyDoc)
	handleFunc(s, "/{$}", Index)

	return s, nil
}

func (s *Server) Close() error {
	s.vms.Close()
	s.vouchers.Close()
	s.DB.Close()
	s.payment.Close()
	return nil
}

func handleFunc(s *Server, httpPath string, fn func(*Server, http.ResponseWriter, *http.Request)) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		fn(s, w, r)
	}
	s.ServeMux.HandleFunc(httpPath, handler)
}

func m[Params, Result any](s *Server, method func(ctx context.Context, s *Server, params Params) (Result, error), paramsTmpl Params) jsonrpc.MethodParams {
	m := func(ctx context.Context, params any) (any, error) {
		result, err := method(ctx, s, params.(Params))
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		return result, nil
	}
	return jsonrpc.MethodParams{Method: m, Params: paramsTmpl}
}

var markdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
)

func renderMarkdown(tmpl *texttemplate.Template, data any) (template.HTML, error) {
	var src bytes.Buffer
	if err := tmpl.Execute(&src, data); err != nil {
		return "", errors.Wrap(err, "")
	}
	var buf bytes.Buffer
	if err := markdown.Convert(src.Bytes(), &buf); err != nil {
		return "", errors.Wrap(err, "")
	}
	return template.HTML(buf.String()), nil
}

func openDB(ctx context.Context, sqliteURI string) (*sql.DB, error) {
	connInitFunc := func(ctx context.Context, conn driver.ConnPrepareContext) error {
		return sqlite.ExecScript(conn.(sqlite.SQLConn), `PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA encoding="UTF-8";`)
	}
	db := sql.OpenDB(sqlite.Connector(sqliteURI, connInitFunc, nil))
	if err := db.Ping(); err != nil {
		return nil, errors.Wrap(err, "")
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	defer conn.Close()
	err = sqlite.ExecScript(conn, schema)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	return db, nil
}

func getScheme(host string) string {
	hostname, _, err := net.SplitHostPort(host)
	if err != nil {
		hostname = host
	}

	scheme := "https"
	if strings.HasSuffix(hostname, ".onion") {
		scheme = "http"
	}
	return scheme
}

//go:embed tmpl/navbar.html
var navbarHTML string
var navbarTmpl = template.Must(template.New("").Parse(navbarHTML))

func commonTmpl() *template.Template {
	return template.Must(navbarTmpl.Clone())
}

type pageCommon struct {
	Navbar struct {
		PathIndex string
	}
}

func getPageCommon(s *Server, r *http.Request) pageCommon {
	c := pageCommon{}
	c.Navbar.PathIndex = "/"
	return c
}

//go:embed tmpl/index.html
var indexHTML string
var indexTmpl = template.Must(commonTmpl().Parse(indexHTML))

func Index(s *Server, w http.ResponseWriter, r *http.Request) {
	page := struct {
		Common   pageCommon
		VMDoc    string
		ProxyDoc string
	}{
		Common:   getPageCommon(s, r),
		VMDoc:    PathVMDoc,
		ProxyDoc: PathProxyDoc,
	}
	indexTmpl.Execute(w, page)
}
