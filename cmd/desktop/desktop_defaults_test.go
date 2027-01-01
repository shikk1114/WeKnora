package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyDesktopSSRFDefaultsFillsWhenUnset(t *testing.T) {
	t.Setenv("SSRF_WHITELIST_EXTRA", "")

	applyDesktopSSRFDefaults()

	require.Equal(t, desktopSSRFWhitelistDefaults, os.Getenv("SSRF_WHITELIST_EXTRA"))
}

func TestApplyDesktopSSRFDefaultsKeepsUserValue(t *testing.T) {
	t.Setenv("SSRF_WHITELIST_EXTRA", "10.0.0.0/8")

	applyDesktopSSRFDefaults()

	require.Equal(t, "10.0.0.0/8", os.Getenv("SSRF_WHITELIST_EXTRA"),
		"用户显式配置的白名单必须完全按他的来，不追加 loopback")
}
