package fetch

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 代理地址无效时，各客户端的报错都不能带出密码（报错会进站点状态、事件与通知）。
func TestInvalidProxyURLErrorHidesPassword(t *testing.T) {
	ctx := context.Background()
	for _, proxyURL := range []string{"http://u:sekret@h:bad", "http://u:se%zzkret@h:1", "u:sekret@127.0.0.1:1", "127.0.0.1:1:u:sekret"} {
		errs := map[string]error{}
		_, errs["chrome"] = NewChromeClient(time.Second, proxyURL).Do(ctx, nil, &Request{URL: "http://127.0.0.1:1/"})
		if errs["chrome"] == nil {
			t.Errorf("chrome accepted %q", proxyURL)
		}
		client, err := NewHTTPClient(time.Second, proxyURL)
		errs["http"] = err
		if err == nil {
			session, _ := NewSession("http://127.0.0.1:1", nil, "")
			_, errs["http request"] = client.Do(ctx, session, &Request{URL: "http://127.0.0.1:1/"})
		}
		_, errs["flaresolverr"] = toFlareProxy(proxyURL)
		for name, err := range errs {
			if err != nil && strings.Contains(err.Error(), "kret") {
				t.Errorf("%s leaks the password of %q: %v", name, proxyURL, err)
			}
		}
	}
}
