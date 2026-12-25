//go:build darwin || windows

package config

import "github.com/zalando/go-keyring"

func readKeyringItem(service, account string) (string, error) {
	return keyring.Get(service, account)
}
