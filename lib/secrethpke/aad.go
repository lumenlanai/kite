package secrethpke

import (
	"encoding/binary"
	"errors"
	"strconv"
)

// ServerAAD binds a key vault server release to the exact owner, target and request.
func ServerAAD(releaseID, ownerSub, bindingID string, authSeq, itemGeneration uint64, targetID, bootID, reqID string) ([]byte, error) {
	return encodeAAD("sb1", releaseID, ownerSub, bindingID, strconv.FormatUint(authSeq, 10), strconv.FormatUint(itemGeneration, 10), targetID, bootID, reqID)
}

// MCPAAD binds an MCP release to its owner, service and one pickup.
func MCPAAD(releaseID, ownerSub, bindingID string, authSeq, itemGeneration uint64, targetID, bootID, reqID string) ([]byte, error) {
	return encodeAAD("mb1", releaseID, ownerSub, bindingID, strconv.FormatUint(authSeq, 10), strconv.FormatUint(itemGeneration, 10), targetID, bootID, reqID)
}

// RuntimeAAD binds a DSH release to the receiving machine's boot and request.
func RuntimeAAD(releaseID, owner, binding string, seq, generation uint64, machine string, epoch uint64, boot, request string) ([]byte, error) {
	return encodeAAD("rt1", releaseID, owner, binding, strconv.FormatUint(seq, 10), strconv.FormatUint(generation, 10), machine, strconv.FormatUint(epoch, 10), boot, request, "DEEPSEEK_API_KEY")
}

func encodeAAD(domain string, fields ...string) ([]byte, error) {
	out := []byte(domain)
	for _, field := range fields {
		if len(field) > 65535 {
			return nil, errors.New("server AAD field too long")
		}
		var size [2]byte
		binary.BigEndian.PutUint16(size[:], uint16(len(field)))
		out = append(out, size[:]...)
		out = append(out, field...)
	}
	return out, nil
}
