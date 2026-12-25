package config

import (
	"os"

	"github.com/zalando/go-keyring"
	ss "github.com/zalando/go-keyring/secret_service"
)

// readKeyringItem uses the same collection and attributes as go-keyring.
// Its high-level Get requests Unlock on both the collection and the item,
// potentially displaying a prompt even for a missing key. Implicit lookups
// must never request an unlock, including if the item locks mid-read.
func readKeyringItem(service, account string) (string, error) {
	svc, err := ss.NewSecretService()
	if err != nil {
		return "", err
	}
	collection := svc.GetLoginCollection()
	locked, err := collection.GetProperty("org.freedesktop.Secret.Collection.Locked")
	if err != nil {
		return "", err
	}
	if locked.Value() != false {
		return "", os.ErrPermission
	}
	items, err := svc.SearchItems(collection, map[string]string{"username": account, "service": service})
	if err != nil {
		return "", err
	}
	if len(items) == 0 {
		return "", keyring.ErrNotFound
	}
	session, err := svc.OpenSession()
	if err != nil {
		return "", err
	}
	defer func() { _ = svc.Close(session) }()
	secret, err := svc.GetSecret(items[0], session.Path())
	if err != nil {
		return "", err
	}
	return string(secret.Value), nil
}
