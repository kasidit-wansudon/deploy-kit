package deployer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// wait asks until the answer is the expected one. The attempts are spread
// evenly over the timeout, and an attempt that hangs uses up only its share.
func (h *HealthCheck) wait(ctx context.Context, hostName, revision string) error {
	address := strings.ReplaceAll(h.URL, "{host}", hostName)
	body := strings.ReplaceAll(h.ExpectBody, "{revision}", revision)
	if revision == "" && strings.Contains(h.ExpectBody, "{revision}") {
		body = "" // a release that this tool did not make
	}
	client := &http.Client{
		Timeout:   h.Timeout / time.Duration(h.Retries),
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true},
		// A redirect to a login or error page is an answer of its own.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	tick := time.NewTicker(client.Timeout)
	defer tick.Stop()
	var err error
	for i := range h.Retries {
		if i > 0 {
			select {
			case <-tick.C:
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err = h.ask(ctx, client, address, body); err == nil {
			return nil
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return fmt.Errorf("health check failed %d times: %w", h.Retries, err)
}

func (h *HealthCheck) ask(ctx context.Context, client *http.Client, address, body string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "deploy-kit")
	res, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != h.ExpectStatus {
		return fmt.Errorf("status %d instead of %d", res.StatusCode, h.ExpectStatus)
	}
	if body != "" {
		got, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil {
			return err
		}
		if !strings.Contains(string(got), body) {
			return fmt.Errorf("status %d, but %q is not in the answer", res.StatusCode, body)
		}
	}
	return nil
}
