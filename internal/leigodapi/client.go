package leigodapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	HostPrimary            = "https://webapi.leigod.com"
	HostFallback           = "https://webapi.nn.com"
	CommonQuery            = "?os_type=4&region_code=1&src_channel=guanwang&lang=zh_CN"
	DefaultRequestTimeout  = 4 * time.Second
	ShutdownRequestTimeout = 2200 * time.Millisecond
	MaxResponseBodyBytes   = 512 * 1024

	CodeSuccess       = 0
	CodeAlreadyPaused = 400803
	OsTypeWindowsWeb  = 4
	DefaultLang       = "zh_CN"
	DefaultUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"
)

var sessionExpiredCodes = map[int]bool{
	400006: true,
	400007: true,
	400008: true,
	400816: true,
	400334: true,
	400027: true,
}

var (
	ErrEmptyToken     = errors.New("empty leigod account_token")
	ErrSessionExpired = errors.New("leigod account_token expired or invalid")
)

type PauseResult struct {
	Changed       bool   `json:"changed"`
	AlreadyPaused bool   `json:"already_paused"`
	HostUsed      string `json:"host_used"`
	Message       string `json:"message"`
}

type UserInfo struct {
	PauseStatusID int64  `json:"pause_status_id"`
	ExpirySeconds int64  `json:"expiry_time_samp"`
	Nickname      string `json:"nickname"`
	MobileMask    string `json:"mobile_num"`
	HostUsed      string `json:"host_used"`
}

type Client struct {
	hosts      []string
	httpClient *http.Client
}

func NewClient(timeout time.Duration, customHosts ...string) *Client {
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	hosts := customHosts
	if len(hosts) == 0 {
		hosts = []string{HostPrimary, HostFallback}
	}
	return &Client{
		hosts: hosts,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (c *Client) postJSON(ctx context.Context, apiPath string, payload any) (*apiEnvelope, string, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("marshal request body: %w", err)
	}

	var errs []string
	for _, host := range c.hosts {
		trimmedHost := strings.TrimRight(host, "/")
		reqURL := trimmedHost + apiPath + CommonQuery
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(bodyBytes))
		if rErr != nil {
			errs = append(errs, fmt.Sprintf("%s: build request: %v", trimmedHost, rErr))
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/plain, */*")
		req.Header.Set("Origin", "https://www.leigod.com")
		req.Header.Set("Referer", "https://www.leigod.com/user/")
		req.Header.Set("User-Agent", DefaultUserAgent)

		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", trimmedHost, doErr))
			continue
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBodyBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			errs = append(errs, fmt.Sprintf("%s: read body: %v", trimmedHost, readErr))
			continue
		}

		respText := string(respBytes)
		if resp.StatusCode == http.StatusTeapot || strings.Contains(respText, "CloudWAF") {
			errs = append(errs, fmt.Sprintf("%s: blocked by WAF (HTTP %d)", trimmedHost, resp.StatusCode))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errs = append(errs, fmt.Sprintf("%s: HTTP %d", trimmedHost, resp.StatusCode))
			continue
		}

		var env apiEnvelope
		if uErr := json.Unmarshal(respBytes, &env); uErr != nil {
			errs = append(errs, fmt.Sprintf("%s: decode json: %v", trimmedHost, uErr))
			continue
		}
		return &env, trimmedHost, nil
	}

	return nil, "", fmt.Errorf("all leigod API hosts failed (%s)", strings.Join(errs, "; "))
}

type tokenBody struct {
	AccountToken string `json:"account_token"`
	Lang         string `json:"lang"`
	OsType       int    `json:"os_type"`
}

func (c *Client) Pause(ctx context.Context, token string) (*PauseResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrEmptyToken
	}

	env, hostUsed, err := c.postJSON(ctx, "/api/user/pause", tokenBody{
		AccountToken: token,
		Lang:         DefaultLang,
		OsType:       OsTypeWindowsWeb,
	})
	if err != nil {
		return nil, err
	}

	if env.Code == CodeSuccess {
		return &PauseResult{
			Changed:       true,
			AlreadyPaused: false,
			HostUsed:      hostUsed,
			Message:       "时长已暂停",
		}, nil
	}
	if env.Code == CodeAlreadyPaused {
		return &PauseResult{
			Changed:       false,
			AlreadyPaused: true,
			HostUsed:      hostUsed,
			Message:       "账号本就处于暂停状态",
		}, nil
	}
	if sessionExpiredCodes[env.Code] {
		return nil, fmt.Errorf("%w (code=%d, msg=%s)", ErrSessionExpired, env.Code, env.Msg)
	}
	return nil, fmt.Errorf("leigod pause API returned code=%d msg=%s", env.Code, env.Msg)
}

func (c *Client) PauseWithRetry(ctx context.Context, token string, maxAttempts int) (*PauseResult, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res, err := c.Pause(ctx, token)
		if err == nil {
			return res, nil
		}
		if errors.Is(err, ErrEmptyToken) || errors.Is(err, ErrSessionExpired) {
			return nil, err
		}
		lastErr = err
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return nil, lastErr
}

func (c *Client) Recover(ctx context.Context, token string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", ErrEmptyToken
	}
	env, _, err := c.postJSON(ctx, "/api/user/recover", tokenBody{
		AccountToken: token,
		Lang:         DefaultLang,
		OsType:       OsTypeWindowsWeb,
	})
	if err != nil {
		return "", err
	}
	if env.Code == CodeSuccess {
		return "已恢复计时", nil
	}
	if env.Code == CodeAlreadyPaused {
		return "当前已在计时状态", nil
	}
	if sessionExpiredCodes[env.Code] {
		return "", fmt.Errorf("%w (code=%d, msg=%s)", ErrSessionExpired, env.Code, env.Msg)
	}
	return "", fmt.Errorf("leigod recover API returned code=%d msg=%s", env.Code, env.Msg)
}

func (c *Client) GetUserInfo(ctx context.Context, token string) (*UserInfo, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, ErrEmptyToken
	}
	env, hostUsed, err := c.postJSON(ctx, "/api/user/info", tokenBody{
		AccountToken: token,
		Lang:         DefaultLang,
		OsType:       OsTypeWindowsWeb,
	})
	if err != nil {
		return nil, err
	}
	if sessionExpiredCodes[env.Code] {
		return nil, fmt.Errorf("%w (code=%d, msg=%s)", ErrSessionExpired, env.Code, env.Msg)
	}
	if env.Code != CodeSuccess {
		return nil, fmt.Errorf("leigod info API returned code=%d msg=%s", env.Code, env.Msg)
	}

	var parsed struct {
		PauseStatusID int64  `json:"pause_status_id"`
		ExpirySeconds int64  `json:"expiry_time_samp"`
		Nickname      string `json:"nickname"`
		MobileNum     string `json:"mobile_num"`
	}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &parsed)
	}
	return &UserInfo{
		PauseStatusID: parsed.PauseStatusID,
		ExpirySeconds: parsed.ExpirySeconds,
		Nickname:      parsed.Nickname,
		MobileMask:    MaskPhone(parsed.MobileNum),
		HostUsed:      hostUsed,
	}, nil
}

func MaskPhone(phone string) string {
	phone = strings.TrimSpace(phone)
	if len(phone) < 7 {
		return phone
	}
	return phone[:3] + "****" + phone[len(phone)-2:]
}
