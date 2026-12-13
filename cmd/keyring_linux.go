package cmd

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/byteness/go-libsecret"
	"github.com/byteness/keyring"
	"github.com/godbus/dbus/v5"
	"github.com/majd/ipatool/v2/pkg/keychain"
)

const (
	secretCollectionLabelProp = "org.freedesktop.Secret.Collection.Label"
	secretCollectionPathPref  = libsecret.DBusPath + "/collection/"
	defaultSecretCollection   = "secret-service"
	secretItemContentTypeJSON = "application/json"
)

var errUnexpectedCollectionLabel = errors.New("unexpected secret service collection label type")

// secretServiceKeyring fixes Secret Service collection lookup in keyring v1.9.0,
// which decodes collection D-Bus paths using GNOME Keyring hex-escaping instead of
// matching org.freedesktop.Secret.Collection.Label (breaking providers like oo7-daemon).
type secretServiceKeyring struct {
	name    string
	conn    *dbus.Conn
	service *libsecret.Service
}

func openKeyring(config keyring.Config) (keychain.Keyring, error) {
	return openKeyringWithSecretService(config, openSecretServiceKeyring)
}

func openKeyringWithSecretService(
	config keyring.Config,
	openSecretService func(keyring.Config) (keychain.Keyring, error),
) (keychain.Keyring, error) {
	backends := config.AllowedBackends
	if backends == nil {
		backends = keyring.AvailableBackends()
	}

	for _, backend := range backends {
		if backend == keyring.SecretServiceBackend {
			ring, err := openSecretService(config)
			if err == nil {
				return ring, nil
			}

			continue
		}

		singleConfig := config
		singleConfig.AllowedBackends = []keyring.BackendType{backend}

		ring, err := keyring.Open(singleConfig)
		if err == nil {
			return ring, nil
		}
	}

	return nil, keyring.ErrNoAvailImpl //nolint:wrapcheck
}

func secretServiceCollectionName(config keyring.Config) string {
	if config.LibSecretCollectionName != "" {
		return config.LibSecretCollectionName
	}

	if config.ServiceName != "" {
		return config.ServiceName
	}

	return defaultSecretCollection
}

func openSecretServiceKeyring(config keyring.Config) (keychain.Keyring, error) {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to D-Bus session bus: %w", err)
	}

	service, err := libsecret.NewService()
	if err != nil {
		return nil, fmt.Errorf("open secret service: %w", err)
	}

	ring := &secretServiceKeyring{
		name:    secretServiceCollectionName(config),
		conn:    conn,
		service: service,
	}

	session, err := service.Open()
	if err != nil {
		return nil, fmt.Errorf("open secret service session: %w", err)
	}

	defer ring.closeSession(session)

	if _, err := service.Collections(); err != nil {
		return nil, fmt.Errorf("list secret service collections: %w", err)
	}

	return ring, nil
}

func (k *secretServiceKeyring) Get(key string) (keyring.Item, error) {
	session, err := k.service.Open()
	if err != nil {
		return keyring.Item{}, fmt.Errorf("open secret service session: %w", err)
	}

	defer k.closeSession(session)

	collection, found, err := k.findCollection()
	if err != nil {
		return keyring.Item{}, err
	}

	if !found {
		return keyring.Item{}, keyring.ErrKeyNotFound //nolint:wrapcheck
	}

	if err := k.ensureCollectionUnlocked(collection); err != nil {
		return keyring.Item{}, err
	}

	items, err := collection.SearchItems(key)
	if err != nil {
		return keyring.Item{}, fmt.Errorf("search secret service items: %w", err)
	}

	if len(items) == 0 {
		return keyring.Item{}, keyring.ErrKeyNotFound //nolint:wrapcheck
	}

	item := items[0]

	locked, err := item.Locked()
	if err != nil {
		return keyring.Item{}, fmt.Errorf("check secret service item lock state: %w", err)
	}

	if locked {
		if err := k.service.Unlock(item); err != nil {
			return keyring.Item{}, fmt.Errorf("unlock secret service item: %w", err)
		}
	}

	secret, err := item.GetSecret(session)
	if err != nil {
		return keyring.Item{}, fmt.Errorf("get secret service item secret: %w", err)
	}

	var ret keyring.Item

	if err := json.Unmarshal(secret.Value, &ret); err != nil {
		return keyring.Item{}, fmt.Errorf("unmarshal secret service item: %w", err)
	}

	return ret, nil
}

func (k *secretServiceKeyring) Set(item keyring.Item) error {
	session, err := k.service.Open()
	if err != nil {
		return fmt.Errorf("open secret service session: %w", err)
	}

	defer k.closeSession(session)

	collection, found, err := k.findCollection()
	if err != nil {
		return err
	}

	if !found {
		collection, err = k.service.CreateCollection(k.name)
		if err != nil {
			return fmt.Errorf("create secret service collection: %w", err)
		}
	}

	if err := k.ensureCollectionUnlocked(collection); err != nil {
		return err
	}

	data, err := json.Marshal(item)
	if err != nil {
		return fmt.Errorf("marshal secret service item: %w", err)
	}

	secret := libsecret.NewSecret(session, []byte{}, data, secretItemContentTypeJSON)

	if _, err := collection.CreateItem(item.Key, secret, true); err != nil {
		return fmt.Errorf("create secret service item: %w", err)
	}

	return nil
}

func (k *secretServiceKeyring) Remove(key string) error {
	collection, found, err := k.findCollection()
	if err != nil {
		return err
	}

	if !found {
		return keyring.ErrKeyNotFound //nolint:wrapcheck
	}

	if err := k.ensureCollectionUnlocked(collection); err != nil {
		return err
	}

	items, err := collection.SearchItems(key)
	if err != nil {
		return fmt.Errorf("search secret service items: %w", err)
	}

	if len(items) == 0 {
		return nil
	}

	item := items[0]

	locked, err := item.Locked()
	if err != nil {
		return fmt.Errorf("check secret service item lock state: %w", err)
	}

	if locked {
		if err := k.service.Unlock(item); err != nil {
			return fmt.Errorf("unlock secret service item: %w", err)
		}
	}

	if err := item.Delete(); err != nil {
		return fmt.Errorf("delete secret service item: %w", err)
	}

	return nil
}

func (k *secretServiceKeyring) findCollection() (*libsecret.Collection, bool, error) {
	collections, err := k.service.Collections()
	if err != nil {
		return nil, false, fmt.Errorf("list secret service collections: %w", err)
	}

	paths := make([]dbus.ObjectPath, len(collections))
	for i, collection := range collections {
		paths[i] = collection.Path()
	}

	idx, found := matchSecretServiceCollection(k.name, paths, func(path dbus.ObjectPath) (string, error) {
		return collectionLabel(k.conn, path)
	})
	if !found {
		return nil, false, nil
	}

	return &collections[idx], true, nil
}

func (k *secretServiceKeyring) ensureCollectionUnlocked(collection *libsecret.Collection) error {
	locked, err := collection.Locked()
	if err != nil {
		return fmt.Errorf("check secret service collection lock state: %w", err)
	}

	if !locked {
		return nil
	}

	if err := k.service.Unlock(collection); err != nil {
		return fmt.Errorf("unlock secret service collection: %w", err)
	}

	return nil
}

func (k *secretServiceKeyring) closeSession(session *libsecret.Session) {
	_ = k.conn.Object(libsecret.DBusServiceName, session.Path()).Call("org.freedesktop.Secret.Session.Close", 0).Err
}

func collectionLabel(conn *dbus.Conn, path dbus.ObjectPath) (string, error) {
	val, err := conn.Object(libsecret.DBusServiceName, path).GetProperty(secretCollectionLabelProp)
	if err != nil {
		return "", fmt.Errorf("get secret service collection label: %w", err)
	}

	label, ok := val.Value().(string)
	if !ok {
		return "", errUnexpectedCollectionLabel
	}

	return label, nil
}

func matchSecretServiceCollection(
	name string,
	paths []dbus.ObjectPath,
	labelOf func(dbus.ObjectPath) (string, error),
) (int, bool) {
	expectedPath := secretCollectionPathPref + name
	caseInsensitiveIdx := -1
	pathFallbackIdx := -1

	for i, colPath := range paths {
		label, err := labelOf(colPath)
		if err == nil {
			if label == name {
				return i, true
			}

			if caseInsensitiveIdx == -1 && strings.EqualFold(label, name) {
				caseInsensitiveIdx = i
			}
		}

		if pathFallbackIdx == -1 && decodeKeyringString(string(colPath)) == expectedPath {
			pathFallbackIdx = i
		}
	}

	if caseInsensitiveIdx != -1 {
		return caseInsensitiveIdx, true
	}

	if pathFallbackIdx != -1 {
		return pathFallbackIdx, true
	}

	return -1, false
}

func decodeKeyringString(src string) string {
	var dst strings.Builder

	for i := 0; i < len(src); i++ {
		if src[i] != '_' {
			dst.WriteByte(src[i])

			continue
		}

		if i+3 > len(src) {
			return src
		}

		decoded, err := hex.DecodeString(src[i+1 : i+3])
		if err != nil {
			return src
		}

		dst.Write(decoded)

		i += 2
	}

	return dst.String()
}
