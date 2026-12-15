//go:build !windows

package main

func hubConnectionCounts(processNames []string, proxyPort, upstreamPort int) (proxy, upstream *int) {
	return nil, nil
}
