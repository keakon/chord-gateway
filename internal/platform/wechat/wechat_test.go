package wechat

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/config"
	"github.com/keakon/chord-gateway/internal/im"
)

// newTestAdapter mirrors NewAdapterForTest without crossing the package
// boundary, so moved tests keep their original shapes.
func newTestAdapter(t *testing.T) *WechatAdapter {
	t.Helper()
	return NewAdapterForTest(t)
}

func TestIlinkGetUpdatesResponseStatusKind(t *testing.T) {
	cases := []struct {
		name string
		resp *ILinkGetUpdatesResponse
		want ilinkGetUpdatesStatus
	}{
		{name: "ok", resp: &ILinkGetUpdatesResponse{Ret: 0}, want: ilinkGetUpdatesStatusOK},
		{name: "empty", resp: &ILinkGetUpdatesResponse{Ret: -1, ErrCode: 0, Msgs: nil}, want: ilinkGetUpdatesStatusEmpty},
		{name: "session expired by errcode", resp: &ILinkGetUpdatesResponse{ErrCode: ILinkSessionExpired}, want: ilinkGetUpdatesStatusSessionExpired},
		{name: "error", resp: &ILinkGetUpdatesResponse{Ret: 1, ErrCode: 500}, want: ilinkGetUpdatesStatusError},
		{name: "nil", resp: nil, want: ilinkGetUpdatesStatusError},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.resp.statusKind(); got != tt.want {
				t.Fatalf("statusKind() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWechatAdapter_HelperMethods(t *testing.T) {
	t.Run("baseURL prefers config then token and trims slash", func(t *testing.T) {
		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = "https://example.com/"
		if got := a.baseURL(); got != "https://example.com" {
			t.Fatalf("baseURL from config = %q", got)
		}
		a.imCfg.Wechat.BaseURL = ""
		a.token.Store(&TokenData{BaseURL: "https://token.example.com/"})
		if got := a.baseURL(); got != "https://token.example.com" {
			t.Fatalf("baseURL from token = %q", got)
		}
		a.token.Store(nil)
		if got := a.baseURL(); got != ILinkDefaultBaseURL {
			t.Fatalf("baseURL empty = %q", got)
		}
	})

	t.Run("botType defaults and tokenString", func(t *testing.T) {
		a := newTestAdapter(t)
		a.token.Store(nil)
		if got := a.botType(); got != ILinkDefaultBotType {
			t.Fatalf("botType = %q", got)
		}
		if got := a.tokenString(); got != "" {
			t.Fatalf("tokenString nil = %q", got)
		}
		a.token.Store(&TokenData{Token: "abc"})
		if got := a.tokenString(); got != "abc" {
			t.Fatalf("tokenString = %q", got)
		}
	})

	t.Run("buildHeaders includes auth when token exists", func(t *testing.T) {
		a := newTestAdapter(t)
		a.token.Store(&TokenData{Token: "abc"})
		h := a.buildHeaders()
		if got := h.Get("Content-Type"); got != "application/json" {
			t.Fatalf("content-type = %q", got)
		}
		if got := h.Get("AuthorizationType"); got != "ilink_bot_token" {
			t.Fatalf("AuthorizationType = %q", got)
		}
		if got := h.Get("Authorization"); got != "Bearer abc" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := h.Get("X-WECHAT-UIN"); got == "" {
			t.Fatal("X-WECHAT-UIN should be set")
		}
	})

	t.Run("randomWechatUIN returns base64 text", func(t *testing.T) {
		got := randomWechatUIN()
		if got == "" || strings.Contains(got, " ") {
			t.Fatalf("randomWechatUIN = %q", got)
		}
	})

	t.Run("Type returns wechat and Disconnect calls cancel", func(t *testing.T) {
		a := newTestAdapter(t)
		called := false
		a.cancel = func() { called = true }
		if got := a.Type(); got != "wechat" {
			t.Fatalf("Type = %q", got)
		}
		a.Disconnect()
		if !called {
			t.Fatal("Disconnect did not call cancel")
		}
	})
}

func TestWechatAdapterTrustedLoginBaseURL(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		raw        string
		want       string
		wantErr    bool
	}{
		{name: "unconfigured HTTPS endpoint", raw: " https://api.example.com/ ", want: "https://api.example.com"},
		{name: "empty fragment rejected", raw: "https://api.example.com/v2#", wantErr: true},
		{name: "encoded hash preserved", raw: "https://api.example.com/v2%23", want: "https://api.example.com/v2%23"},
		{name: "configured endpoint matches case-insensitively", configured: "HTTPS://API.EXAMPLE.COM/root/", raw: "https://api.example.com/v2/", want: "https://api.example.com/v2"},
		{name: "userinfo rejected", raw: "https://user@api.example.com", wantErr: true},
		{name: "missing host rejected", raw: "https:///path", wantErr: true},
		{name: "unconfigured HTTP rejected", raw: "http://api.example.com", wantErr: true},
		{name: "explicit remote HTTP rejected", configured: "http://api.example.com", raw: "http://api.example.com", wantErr: true},
		{name: "explicit loopback HTTP rejected", configured: "http://[::1]:8080", raw: "http://[::1]:8080", wantErr: true},
		{name: "implicit loopback HTTP rejected", raw: "http://127.0.0.1", wantErr: true},
		{name: "configured scheme mismatch rejected", configured: "https://api.example.com", raw: "http://api.example.com", wantErr: true},
		{name: "configured host mismatch rejected", configured: "https://api.example.com", raw: "https://evil.example.com", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestAdapter(t)
			a.imCfg.Wechat.BaseURL = tt.configured
			got, err := a.trustedLoginBaseURL(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("trustedLoginBaseURL(%q) = %q, want error", tt.raw, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("trustedLoginBaseURL(%q) = %q, %v; want %q", tt.raw, got, err, tt.want)
			}
		})
	}
}

func TestWechatDoesNotFollowRedirects(t *testing.T) {
	var mu sync.Mutex
	var targetHits int
	var targetAuth string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHits++
		targetAuth = r.Header.Get("Authorization")
		mu.Unlock()
	}))
	defer target.Close()
	targetURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, targetPort, err := net.SplitHostPort(targetURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	targetHost := "api.subdomain.example.test:" + targetPort
	targetURL.Host = targetHost
	targetAddress := target.Listener.Addr().String()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	// The test deliberately uses a different TLS host; the redirect must be
	// rejected before this transport needs to validate the target certificate.
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only TLS endpoints
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == targetHost {
			address = targetAddress
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	t.Cleanup(transport.CloseIdleConnections)
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		http.Redirect(w, r, targetURL.String(), http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	var httpTargetHits int
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		httpTargetHits++
		mu.Unlock()
	}))
	defer httpTarget.Close()
	imCfg := config.IMAdapterConfig{Wechat: &config.WechatConfig{BaseURL: source.URL}}
	a, err := NewWechatAdapter(nil, imCfg, &config.Paths{StateDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.httpClient.Transport = transport
	a.token.Store(&TokenData{Token: "sample-bearer"})

	tests := []struct {
		name         string
		request      func() (*http.Response, error)
		wantMethod   string
		wantPath     string
		wantBody     string
		wantLocation string
	}{
		{
			name: "GET",
			request: func() (*http.Response, error) {
				return a.apiGet("get")
			},
			wantMethod:   http.MethodGet,
			wantPath:     "/get",
			wantLocation: targetURL.String(),
		},
		{
			name: "POST through shared client",
			request: func() (*http.Response, error) {
				return a.apiPost("ilink/bot/getupdates", map[string]string{"kind": "poll"})
			},
			wantMethod:   http.MethodPost,
			wantPath:     "/ilink/bot/getupdates",
			wantBody:     `{"kind":"poll"}`,
			wantLocation: targetURL.String(),
		},
		{
			name: "POST through message client",
			request: func() (*http.Response, error) {
				return a.apiPost("ilink/bot/sendmessage", map[string]string{"kind": "message"})
			},
			wantMethod:   http.MethodPost,
			wantPath:     "/ilink/bot/sendmessage",
			wantBody:     `{"kind":"message"}`,
			wantLocation: targetURL.String(),
		},
		{
			name: "GET to plain HTTP redirect target",
			request: func() (*http.Response, error) {
				return a.apiGet("get-http")
			},
			wantMethod:   http.MethodGet,
			wantPath:     "/get-http",
			wantLocation: httpTarget.URL,
		},
	}
	type sourceRequest struct {
		method string
		path   string
		auth   string
		body   string
	}
	var sourceRequests []sourceRequest
	source.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read source request body: %v", readErr)
		}
		mu.Lock()
		sourceRequests = append(sourceRequests, sourceRequest{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			body:   string(body),
		})
		mu.Unlock()
		location := targetURL.String()
		if r.URL.Path == "/get-http" {
			location = httpTarget.URL
		}
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := tt.request()
			if err != nil {
				t.Fatalf("request error = %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusTemporaryRedirect {
				t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusTemporaryRedirect)
			}
			if got := resp.Header.Get("Location"); got != tt.wantLocation {
				t.Fatalf("location = %q, want %q", got, tt.wantLocation)
			}
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if targetHits != 0 || targetAuth != "" {
		t.Fatalf("redirect target hits=%d authorization=%q, want no target request", targetHits, targetAuth)
	}
	if httpTargetHits != 0 {
		t.Fatalf("plain HTTP redirect target hits=%d, want no target request", httpTargetHits)
	}
	if len(sourceRequests) != len(tests) {
		t.Fatalf("source request count = %d, want %d", len(sourceRequests), len(tests))
	}
	for i, tt := range tests {
		if sourceRequests[i].method != tt.wantMethod {
			t.Errorf("request %d method = %q, want %q", i, sourceRequests[i].method, tt.wantMethod)
		}
		if sourceRequests[i].path != tt.wantPath {
			t.Errorf("request %d path = %q, want %q", i, sourceRequests[i].path, tt.wantPath)
		}
		if sourceRequests[i].auth != "Bearer sample-bearer" {
			t.Errorf("request %d authorization = %q, want bearer on source", i, sourceRequests[i].auth)
		}
		if sourceRequests[i].body != tt.wantBody {
			t.Errorf("request %d body = %q, want %q", i, sourceRequests[i].body, tt.wantBody)
		}
	}
}

func TestWechatRejectsInsecureSavedEndpoint(t *testing.T) {
	a := newTestAdapter(t)
	a.tokenFile = filepath.Join(t.TempDir(), "token.json")
	for _, tc := range []struct {
		name    string
		baseURL string
	}{
		{name: "remote HTTP", baseURL: "http://api.example.com"},
		{name: "empty fragment", baseURL: "https://api.example.com/v2#"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(TokenData{BaseURL: tc.baseURL})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.tokenFile, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if token := a.loadToken(); token != nil {
				t.Errorf("accepted saved endpoint %q without an explicit override", tc.baseURL)
			}
		})
	}
}

func TestWechatRejectsInvalidRenewalEndpoint(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"status":"confirmed","baseurl":"http://api.example.com"}`)
	}))
	defer ts.Close()
	a := newTestAdapter(t)
	a.imCfg.Wechat.BaseURL = ts.URL
	original := a.token.Load()
	a.pollQRStatusForRelogin(t.Context(), "qr")
	if a.token.Load() != original || a.loadToken() != nil {
		t.Fatal("invalid renewal replaced or saved a token")
	}
}

func TestWechatAdapter_APIHelpers(t *testing.T) {
	t.Run("apiGet and apiPost send expected request", func(t *testing.T) {
		var gotMethod, gotPath, gotAuth string
		var gotBody map[string]any
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path + "?" + r.URL.RawQuery
			gotAuth = r.Header.Get("Authorization")
			if r.Method == http.MethodPost {
				defer r.Body.Close()
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Fatalf("decode request body: %v", err)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer ts.Close()

		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = ts.URL
		a.token.Store(&TokenData{Token: "abc"})

		resp, err := a.apiGet("foo/bar")
		if err != nil {
			t.Fatalf("apiGet error = %v", err)
		}
		_ = resp.Body.Close()
		if gotMethod != http.MethodGet || gotPath != "/foo/bar?" || gotAuth != "Bearer abc" {
			t.Fatalf("GET method=%q path=%q auth=%q", gotMethod, gotPath, gotAuth)
		}

		resp, err = a.apiPost("foo/post", map[string]any{"x": "y"})
		if err != nil {
			t.Fatalf("apiPost error = %v", err)
		}
		_ = resp.Body.Close()
		if gotMethod != http.MethodPost || gotPath != "/foo/post?" {
			t.Fatalf("POST method=%q path=%q", gotMethod, gotPath)
		}
		if gotBody["x"] != "y" {
			t.Fatalf("body = %#v", gotBody)
		}
	})

	t.Run("apiPost requires account", func(t *testing.T) {
		a := newTestAdapter(t)
		a.token.Store(nil)
		if _, err := a.apiPost("foo", nil); err == nil {
			t.Fatal("missing account accepted")
		}
	})
}

func TestWechatAdapter_QRAndUpdatesHelpers(t *testing.T) {
	t.Run("getBotQRCode and getQRCodeStatus decode JSON", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "get_bot_qrcode"):
				_, _ = io.WriteString(w, `{"qrcode":"qr-id","qrcode_img_content":"https://qr"}`)
			case strings.Contains(r.URL.Path, "get_qrcode_status"):
				_, _ = io.WriteString(w, `{"status":"confirmed","bot_token":"tok","baseurl":"https://api","ilink_bot_id":"bot","ilink_user_id":"u1"}`)
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
		}))
		defer ts.Close()

		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = ts.URL
		qr, err := a.getBotQRCode()
		if err != nil || qr.QRCode != "qr-id" || qr.QRCodeImgContent != "https://qr" {
			t.Fatalf("getBotQRCode = %#v, %v", qr, err)
		}
		status, err := a.getQRCodeStatus("qr-id")
		if err != nil || status.Status != "confirmed" || status.BotToken != "tok" {
			t.Fatalf("getQRCodeStatus = %#v, %v", status, err)
		}
	})

	t.Run("getUpdates posts sync buf and decodes JSON", func(t *testing.T) {
		var gotReq ILinkGetUpdatesRequest
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			_, _ = io.WriteString(w, `{"ret":0,"get_updates_buf":"next","msgs":[]}`)
		}))
		defer ts.Close()

		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = ts.URL
		a.syncBuf = "prev"
		resp, err := a.getUpdates()
		if err != nil {
			t.Fatalf("getUpdates error = %v", err)
		}
		if gotReq.GetUpdatesBuf != "prev" || gotReq.BaseInfo.ChannelVersion != ILinkChannelVersion {
			t.Fatalf("request = %#v", gotReq)
		}
		if resp.GetUpdatesBuf != "next" {
			t.Fatalf("response = %#v", resp)
		}
	})
}

func TestWechatAdapter_IgnoresUnsupportedMessages(t *testing.T) {
	a := newTestAdapter(t)
	a.receiveIncomingMessage(a.ctx, ILinkMessage{MessageType: ILinkMessageTypeBot, FromUserID: "u1"}, a.token.Load())
	a.receiveIncomingMessage(a.ctx, ILinkMessage{MessageType: ILinkMessageTypeUser, FromUserID: "u1", ItemList: []ILinkItem{{Type: 99}}}, a.token.Load())
	if len(a.replyContexts) != 0 {
		t.Fatalf("context tokens = %#v", a.replyContexts)
	}
}

func TestWechatAdapter_SendAndSplit(t *testing.T) {
	t.Run("sendMessage rejects non-JSON 200 and reports session expiry", func(t *testing.T) {
		var hit int
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit++
			if hit == 1 {
				_, _ = io.WriteString(w, `ok`)
				return
			}
			_, _ = io.WriteString(w, `{"errcode":-14,"errmsg":"expired"}`)
		}))
		defer ts.Close()

		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = ts.URL
		if err := a.sendMessage(t.Context(), a.token.Load(), ILinkSendMessageRequest{}); err == nil {
			t.Fatal("sendMessage accepted an unknown non-JSON outcome")
		}
		err := a.sendMessage(t.Context(), a.token.Load(), ILinkSendMessageRequest{})
		if err == nil || !strings.Contains(err.Error(), "errcode=-14") {
			t.Fatalf("sendMessage session error = %v", err)
		}
	})

	t.Run("SendText sends split segments with context token", func(t *testing.T) {
		var bodies []ILinkSendMessageRequest
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer r.Body.Close()
			var body ILinkSendMessageRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			bodies = append(bodies, body)
			_, _ = io.WriteString(w, `{"errcode":0}`)
		}))
		defer ts.Close()

		a := newTestAdapter(t)
		a.imCfg.Wechat.BaseURL = ts.URL
		a.token.Store(&TokenData{AccountID: "bot"})
		a.cachePairedContext("bot", "chat-1", "ctx-1", true)
		longText := strings.Repeat("a", ILinkMaxMessageLen+10)
		if err := a.SendText("chat-1", longText); err != nil {
			t.Fatalf("SendText error = %v", err)
		}
		if len(bodies) < 2 {
			t.Fatalf("expected split segments, got %d", len(bodies))
		}
		if bodies[0].Msg.ContextToken != "ctx-1" || bodies[0].Msg.ToUserID != "chat-1" || bodies[0].Msg.MessageType != ILinkMessageTypeBot {
			t.Fatalf("first body = %#v", bodies[0])
		}
	})
}

func TestWechatAdapterTokenPersistence(t *testing.T) {
	t.Run("token persistence round trip and invalid files", func(t *testing.T) {
		a := newTestAdapter(t)
		a.token.Store(&TokenData{Token: "tok", BaseURL: "https://api", AccountID: "acc", UserID: "u1", SavedAt: "now"})
		a.saveToken()
		loaded := a.loadToken()
		if loaded == nil || loaded.Token != "tok" || loaded.AccountID != "acc" {
			t.Fatalf("loaded token = %#v", loaded)
		}
		if err := os.WriteFile(a.tokenFile, []byte("not-json"), 0o600); err != nil {
			t.Fatalf("write invalid token file: %v", err)
		}
		if got := a.loadToken(); got != nil {
			t.Fatalf("invalid token file should return nil, got %#v", got)
		}
	})

	t.Run("clearToken removes persisted token", func(t *testing.T) {
		a := newTestAdapter(t)
		a.token.Store(&TokenData{Token: "tok", BaseURL: "https://api", AccountID: "acc", UserID: "u1", SavedAt: "now"})
		a.saveToken()
		if _, err := os.Stat(a.tokenFile); err != nil {
			t.Fatalf("token file should exist before clearToken: %v", err)
		}
		if filepath.Base(filepath.Dir(a.tokenFile)) != "wechat" {
			t.Fatalf("default token path = %q, want a wechat subdirectory", a.tokenFile)
		}
		a.clearToken()
		if a.token.Load() != nil {
			t.Fatalf("token=%#v after clearToken", a.token.Load())
		}
		if _, err := os.Stat(a.tokenFile); !os.IsNotExist(err) {
			t.Fatalf("token file should be removed, stat error = %v", err)
		}
	})

	t.Run("custom token path persists outside default storage dir", func(t *testing.T) {
		a := newTestAdapter(t)
		customPath := filepath.Join(t.TempDir(), "secrets", "wechat-token.json")
		a.tokenFile = customPath
		a.token.Store(&TokenData{Token: "custom", BaseURL: "https://api", AccountID: "acc", UserID: "u1", SavedAt: "now"})
		a.saveToken()
		if _, err := os.Stat(customPath); err != nil {
			t.Fatalf("custom token file should exist: %v", err)
		}
		loaded := a.loadToken()
		if loaded == nil || loaded.Token != "custom" {
			t.Fatalf("loaded custom token = %#v", loaded)
		}
	})

	t.Run("adapter sender segments by iLink code-point budget", func(t *testing.T) {
		a := newTestAdapter(t)
		sender, err := a.wechatTextSender()
		if err != nil {
			t.Fatalf("wechatTextSender error = %v", err)
		}
		if got, err := a.wechatTextSender(); err != nil || got != sender {
			t.Fatal("wechatTextSender built a second sender instance")
		}
		segments, err := sender.Segments(strings.Repeat("a", ILinkMaxMessageLen+1))
		if err != nil {
			t.Fatalf("Segments error = %v", err)
		}
		if len(segments) != 2 || len([]rune(segments[0])) != ILinkMaxMessageLen {
			t.Fatalf("Segments = %d parts, first %d runes", len(segments), len([]rune(segments[0])))
		}
		// Multi-byte runes must survive segmentation intact: 2*2048+1 code
		// points forces a split between four-byte runes, and the code-point
		// measure pins three segments where a byte measure would need nine.
		emoji := strings.Repeat("\U0001F642", 2*ILinkMaxMessageLen+1)
		segments, err = sender.Segments(emoji)
		if err != nil {
			t.Fatalf("Segments emoji error = %v", err)
		}
		if len(segments) != 3 {
			t.Fatalf("emoji Segments = %d parts, want 3", len(segments))
		}
		joined := strings.Join(segments, "")
		if joined != emoji {
			t.Fatalf("emoji segmentation altered content: %d parts", len(segments))
		}
		for _, seg := range segments {
			if len([]rune(seg)) > ILinkMaxMessageLen {
				t.Fatalf("segment exceeds iLink budget: %d runes", len([]rune(seg)))
			}
		}
	})

	t.Run("sleep returns when context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		im.SleepCtx(ctx, time.Second)
		if time.Since(start) > 100*time.Millisecond {
			t.Fatalf("sleep took too long after cancel")
		}
	})
}

// NewWechatAdapter keeps loading credentials without a host; the gateway never
// starts legacy writers from the constructor.
func TestNewWechatAdapterWithoutHostLoadsToken(t *testing.T) {
	dir := t.TempDir()
	wechatDir := filepath.Join(dir, "wechat")
	if err := os.MkdirAll(wechatDir, 0o700); err != nil {
		t.Fatalf("create wechat dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wechatDir, "token.json"), []byte(`{"token":"tok","baseUrl":"https://api","accountId":"acc","userId":"u1","savedAt":"now"}`), 0o600); err != nil {
		t.Fatalf("write token.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wechatDir, "sync-buf.json"), []byte(`{"version":1,"account_id":"acc","get_updates_buf":"sync-1"}`), 0o600); err != nil {
		t.Fatalf("write sync-buf.json: %v", err)
	}
	paths := &config.Paths{StateDir: dir}
	a, err := NewWechatAdapter(
		&config.Config{IMs: []config.IMAdapterConfig{{Wechat: &config.WechatConfig{}}}},
		config.IMAdapterConfig{Wechat: &config.WechatConfig{}},
		paths,
		nil,
	)
	if err != nil {
		t.Fatalf("NewWechatAdapter error = %v", err)
	}
	tok := a.token.Load()
	if tok == nil || tok.Token != "tok" || a.syncBuf != "" {
		t.Fatalf("adapter token=%#v syncBuf=%q", tok, a.syncBuf)
	}
}
