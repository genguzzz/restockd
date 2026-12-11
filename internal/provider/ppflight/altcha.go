package ppflight

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ALTCHA v2 工作量证明（登录页 altcha-widget）：
//
//   - GET /dashboard/security/altcha/challenge/<scope> 返回 {parameters:{algorithm:"PBKDF2/SHA-256", cost, keyLength,
//     keyPrefix, nonce, salt, ...}, signature}。
//   - 客户端从 counter=0 起逐个尝试：password = nonce 字节 + counter（大端 uint32），PBKDF2(password, salt, cost, keyLength)
//     的结果以 keyPrefix 开头即为解（keyPrefix 是服务端在某个小 counter 上算出的完整前缀，期望尝试次数有限）。
//   - 提交 altcha 字段：base64(JSON{challenge:{parameters,signature}, solution:{counter, derivedKey, time}})。
//     parameters 原样回传（服务端据 signature 校验）。

// altchaChallenge 挑战原文；Parameters 保留原始 JSON 以便原样回传。
type altchaChallenge struct {
	Parameters json.RawMessage `json:"parameters"`
	Signature  string          `json:"signature"`
}

type altchaParameters struct {
	Algorithm string `json:"algorithm"`
	Cost      int    `json:"cost"`
	KeyLength int    `json:"keyLength"`
	KeyPrefix string `json:"keyPrefix"`
	Nonce     string `json:"nonce"`
	Salt      string `json:"salt"`
}

type altchaSolution struct {
	Counter    uint32  `json:"counter"`
	DerivedKey string  `json:"derivedKey"`
	Time       float64 `json:"time"`
}

// altchaMaxCounter 最多尝试的 counter 数，防止异常挑战（如前缀过长）把 CPU 跑满。
const altchaMaxCounter = 5_000_000

// solveAltcha 多核并行求解，返回可直接填入表单 altcha 字段的 payload。
func solveAltcha(ctx context.Context, raw []byte) (string, error) {
	var challenge altchaChallenge
	if err := json.Unmarshal(raw, &challenge); err != nil {
		return "", fmt.Errorf("altcha: decode challenge: %w", err)
	}
	var params altchaParameters
	if err := json.Unmarshal(challenge.Parameters, &params); err != nil {
		return "", fmt.Errorf("altcha: decode parameters: %w", err)
	}
	newHash, err := altchaHash(params.Algorithm)
	if err != nil {
		return "", err
	}
	nonce, err := hex.DecodeString(params.Nonce)
	if err != nil {
		return "", fmt.Errorf("altcha: nonce: %w", err)
	}
	salt, err := hex.DecodeString(params.Salt)
	if err != nil {
		return "", fmt.Errorf("altcha: salt: %w", err)
	}
	prefix := strings.ToLower(params.KeyPrefix)
	if prefix == "" || params.Cost <= 0 {
		return "", fmt.Errorf("altcha: incomplete challenge")
	}
	keyLength := params.KeyLength
	if keyLength <= 0 {
		keyLength = 32
	}
	var prefixBytes []byte
	if len(prefix)%2 == 0 {
		if prefixBytes, err = hex.DecodeString(prefix); err != nil {
			return "", fmt.Errorf("altcha: key prefix: %w", err)
		}
	}

	start := time.Now()
	workers := max(1, min(runtime.NumCPU(), 8))
	var (
		found   atomic.Bool
		once    sync.Once
		answer  altchaSolution
		wg      sync.WaitGroup
		failure error
	)
	for worker := range workers {
		wg.Add(1)
		go func(first uint32) {
			defer wg.Done()
			password := make([]byte, len(nonce)+4)
			copy(password, nonce)
			for counter := first; counter < altchaMaxCounter; counter += uint32(workers) {
				if found.Load() {
					return
				}
				if counter%64 == first%64 && ctx.Err() != nil {
					return
				}
				binary.BigEndian.PutUint32(password[len(nonce):], counter)
				key, err := pbkdf2.Key(newHash, string(password), salt, params.Cost, keyLength)
				if err != nil {
					once.Do(func() { failure = err; found.Store(true) })
					return
				}
				if matchesPrefix(key, prefixBytes, prefix) {
					once.Do(func() {
						answer = altchaSolution{Counter: counter, DerivedKey: hex.EncodeToString(key)}
						found.Store(true)
					})
					return
				}
			}
		}(uint32(worker))
	}
	wg.Wait()
	if failure != nil {
		return "", fmt.Errorf("altcha: %w", failure)
	}
	if answer.DerivedKey == "" {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", errors.New("altcha: no solution within counter limit")
	}
	answer.Time = float64(time.Since(start).Milliseconds())
	payload, err := json.Marshal(map[string]any{"challenge": challenge, "solution": answer})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(payload), nil
}

func matchesPrefix(key, prefixBytes []byte, prefix string) bool {
	if prefixBytes != nil {
		return bytes.HasPrefix(key, prefixBytes)
	}
	return strings.HasPrefix(hex.EncodeToString(key), prefix)
}

func altchaHash(algorithm string) (func() hash.Hash, error) {
	switch strings.ToUpper(algorithm) {
	case "PBKDF2/SHA-256", "":
		return sha256.New, nil
	case "PBKDF2/SHA-384":
		return sha512.New384, nil
	case "PBKDF2/SHA-512":
		return sha512.New, nil
	}
	return nil, fmt.Errorf("altcha: unsupported algorithm %q", algorithm)
}
