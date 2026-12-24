// Package signer 负责部署任务的 Ed25519 签名与验签。
//
// 即使面板数据库被篡改，改过的任务也过不了验签，Agent 不会执行。
package signer

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

var (
	// ErrExpired 任务签名已过期
	ErrExpired = errors.New("job signature expired")
	// ErrBadSignature 任务签名不匹配
	ErrBadSignature = errors.New("job signature invalid")
)

// Sign 用面板私钥给任务签名，返回 base64
func Sign(priv ed25519.PrivateKey, job *api.Job) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, job.SigningPayload()))
}

// Verify 校验签名与过期时间
func Verify(pub ed25519.PublicKey, job *api.Job) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("panel public key has wrong size %d", len(pub))
	}
	if time.Now().Unix() > job.Exp {
		return ErrExpired
	}
	sig, err := base64.StdEncoding.DecodeString(job.Signature)
	if err != nil {
		return ErrBadSignature
	}
	if !ed25519.Verify(pub, job.SigningPayload(), sig) {
		return ErrBadSignature
	}
	return nil
}
