package app

// 连接密码的同步加密。连接、分组、收藏与 Gist 载荷本身都保持明文，
// 只有连接密码用同步口令加密后写入载荷；口令本身不进 Gist，只存本机加密凭证库。
//
// 信封格式：dbfly-enc:v1:<base64url(salt)>.<base64url(nonce)>.<base64url(ciphertext)>
// 旧版本会把整个 Gist 载荷加密；无前缀的内容按明文 JSON 读取，保证平滑迁移。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/xywendz/db-fly/internal/domain"
	"golang.org/x/crypto/pbkdf2"
)

const (
	syncEnvelopePrefix     = "dbfly-enc:v1:"
	syncPasswordKey        = "sync/password"
	syncPasswordIterations = 120_000
	syncSaltSize           = 16
)

var (
	errSyncPasswordRequired = errors.New("远端同步数据已加密，请先在设置中填写同步密码")
	errSyncPasswordInvalid  = errors.New("同步密码错误，或远端同步数据已损坏")
)

// sealSyncContent 用密码加密载荷文本；密码为空时保持明文（兼容旧行为）。
func sealSyncContent(content, password string) (string, error) {
	if password == "" {
		return content, nil
	}
	salt := make([]byte, syncSaltSize)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("生成同步加密盐失败: %w", err)
	}
	key := pbkdf2.Key([]byte(password), salt, syncPasswordIterations, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("生成同步加密随机数失败: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, []byte(content), nil)
	enc := base64.RawURLEncoding
	return syncEnvelopePrefix + enc.EncodeToString(salt) + "." +
		enc.EncodeToString(nonce) + "." + enc.EncodeToString(sealed), nil
}

// openSyncContent 解密信封；明文内容原样返回。密码缺失或错误时给出可操作的错误。
func openSyncContent(content, password string) (string, error) {
	if !strings.HasPrefix(content, syncEnvelopePrefix) {
		return content, nil
	}
	if password == "" {
		return "", errSyncPasswordRequired
	}
	parts := strings.Split(strings.TrimPrefix(content, syncEnvelopePrefix), ".")
	if len(parts) != 3 {
		return "", errSyncPasswordInvalid
	}
	enc := base64.RawURLEncoding
	salt, err1 := enc.DecodeString(parts[0])
	nonce, err2 := enc.DecodeString(parts[1])
	ciphertext, err3 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || len(salt) != syncSaltSize {
		return "", errSyncPasswordInvalid
	}
	key := pbkdf2.Key([]byte(password), salt, syncPasswordIterations, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errSyncPasswordInvalid
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errSyncPasswordInvalid
	}
	return string(plain), nil
}

// decodeSealedPayload 只用于读取旧版本整体加密的 Gist；新版写入的是明文载荷。
func decodeSealedPayload(content, password string) (domain.SyncPayload, error) {
	plain, err := openSyncContent(content, password)
	if err != nil {
		return domain.SyncPayload{}, err
	}
	return decodePayload(plain)
}
