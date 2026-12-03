// Package agora issues Agora RTC credentials for shares whose Host chose an
// Agora relay. Private ADR-P0001 owns the decision and its boundaries.
package agora

import (
	"bytes"
	"compress/zlib"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strconv"
)

// AccessToken2 layout follows the MIT-licensed Agora reference implementation
// (github.com/AgoraIO/Tools, DynamicKey/AgoraDynamicKey/go/src); see
// licenses/agora-tools-MIT.txt. Only the single-service RTC form is needed.
const (
	tokenVersion          = "007"
	serviceRTC            = 1
	privilegeJoinChannel  = 1
	privilegePublishAudio = 2
	privilegePublishVideo = 3
	privilegePublishData  = 4
)

// tokenRequest describes one RTC token. Lifetime bounds both the token and its
// privileges, in seconds after IssuedAt. A subscriber may only join; with
// co-host authentication enabled, Agora refuses its publications.
type tokenRequest struct {
	appID, certificate, channel string
	uid                         uint32
	publisher                   bool
	issuedAt, salt, lifetime    uint32
}

func (request tokenRequest) build() (string, error) {
	if !hex32(request.appID) || !hex32(request.certificate) {
		return "", errors.New("Agora App ID and certificate must be 32 hexadecimal characters")
	}
	privileges := []uint16{privilegeJoinChannel}
	if request.publisher {
		privileges = append(privileges, privilegePublishAudio, privilegePublishVideo, privilegePublishData)
	}
	uid := ""
	if request.uid != 0 {
		uid = strconv.FormatUint(uint64(request.uid), 10)
	}

	var body bytes.Buffer
	putString(&body, request.appID)
	putUint32(&body, request.issuedAt)
	putUint32(&body, request.lifetime)
	putUint32(&body, request.salt)
	putUint16(&body, 1) // service count
	putUint16(&body, serviceRTC)
	putUint16(&body, uint16(len(privileges)))
	for _, privilege := range privileges { // ascending, as the reference packs its map
		putUint16(&body, privilege)
		putUint32(&body, request.lifetime)
	}
	putString(&body, request.channel)
	putString(&body, uid)

	key := sign(uint32Bytes(request.issuedAt), []byte(request.certificate))
	key = sign(uint32Bytes(request.salt), key)
	signature := sign(key, body.Bytes())

	var content bytes.Buffer
	putString(&content, string(signature))
	content.Write(body.Bytes())
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(content.Bytes()); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	return tokenVersion + base64.StdEncoding.EncodeToString(compressed.Bytes()), nil
}

func sign(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

func hex32(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 32 && err == nil
}

func uint32Bytes(value uint32) []byte {
	return binary.LittleEndian.AppendUint32(nil, value)
}

func putUint16(buffer *bytes.Buffer, value uint16) {
	buffer.Write(binary.LittleEndian.AppendUint16(nil, value))
}

func putUint32(buffer *bytes.Buffer, value uint32) {
	buffer.Write(uint32Bytes(value))
}

func putString(buffer *bytes.Buffer, value string) {
	putUint16(buffer, uint16(len(value)))
	buffer.WriteString(value)
}
