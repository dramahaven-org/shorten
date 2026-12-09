// Package sign holds the signing primitives shared by provider connectors.
package sign

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
)

// HMACSHA1Base64 returns base64(HMAC-SHA1(key, data)), the scheme DramaWave uses
// for its per-request "sign" header.
func HMACSHA1Base64(key string, data []byte) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write(data)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// MD5Hex returns the lowercase hex MD5 of data.
//
// MD5 here is a protocol requirement (DramaWave's OAuth signature), not a
// security choice.
func MD5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// MD5HexString is MD5Hex over a string.
func MD5HexString(s string) string { return MD5Hex([]byte(s)) }
