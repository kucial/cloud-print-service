//go:build gui && !windows

package main

import "context"

func startNativePanel(ctx context.Context, p *panel, configPath string) (func(), func(), error) {
	url, err := p.Listen(ctx)
	if err != nil {
		return nil, nil, err
	}
	return func() { _ = openBrowser(url) }, func() {}, nil
}
