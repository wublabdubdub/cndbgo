package offline

import (
	"context"
	"fmt"
	"net/http"

	"github.com/wublabdubdub/cndbgo/internal/core"
)

func fetch(ctx context.Context, client *http.Client, mirror, name string) (*http.Response, error) {
	locator, err := core.MirrorURL(mirror, name)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, locator, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", core.UserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	if client == nil {
		client = http.DefaultClient
	}
	safe := *client
	safe.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 || (next.URL.Scheme != "http" && next.URL.Scheme != "https") ||
			(via[len(via)-1].URL.Scheme == "https" && next.URL.Scheme != "https") {
			return fmt.Errorf("拒绝分发源重定向 %s", next.URL.Redacted())
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(next, via)
		}
		return nil
	}
	return safe.Do(req)
}
