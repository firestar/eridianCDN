package dnstest

import (
	"encoding/binary"
	"time"

	"eridian/internal/acmedns"
)

// signTransfer signs the messages of a zone transfer answering a request
// with MAC reqMAC (RFC 8945 5.3.1) as s.axfrSign says. s.mu is held.
func (s *Server) signTransfer(msgs [][]byte, reqMAC []byte, alg string) [][]byte {
	cfg := s.axfrSign
	secret := s.TSIGSecret
	if cfg.Forge == "wrong_key" {
		secret = []byte("not-the-key-not-the-key-not-the-key")
	}
	now := uint64(time.Now().Unix())
	const fudge = 300
	out := make([][]byte, len(msgs))
	prior, pending := reqMAC, []byte(nil)
	for i, m := range msgs {
		last := i == len(msgs)-1
		sign := i == 0 || last || cfg.Every <= 1 || i%cfg.Every == 0
		if cfg.Forge == "unsigned" || (cfg.Forge == "unsigned_last" && last) {
			sign = false
		}
		if !sign {
			out[i] = m
			pending = append(pending, m...)
			continue
		}
		data := binary.BigEndian.AppendUint16(nil, uint16(len(prior)))
		data = append(data, prior...)
		data = append(data, pending...)
		data = append(data, m...)
		var mac []byte
		var err error
		if i == 0 {
			mac, err = acmedns.TSIGMAC(secret, data, acmedns.TSIGVariables{KeyName: s.TSIGName, Algorithm: alg, TimeSigned: now, Fudge: fudge})
		} else {
			mac, err = acmedns.TSIGTimersMAC(secret, alg, data, now, fudge)
		}
		if err != nil {
			panic("dnstest: sign transfer: " + err.Error())
		}
		if (cfg.Forge == "first" && i == 0) || (cfg.Forge == "last" && last) {
			mac = append([]byte(nil), mac...)
			mac[0] ^= 0xff
		}
		out[i] = appendTSIG(m, s.TSIGName, alg, now, fudge, mac)
		prior, pending = mac, nil
	}
	return out
}

// appendTSIG appends a TSIG record with mac to msg (ARCOUNT + 1).
func appendTSIG(msg []byte, keyName, alg string, now uint64, fudge uint16, mac []byte) []byte {
	var rd []byte
	rd = append(rd, acmedns.NameWire(alg)...)
	rd = append(rd, byte(now>>40), byte(now>>32))
	rd = binary.BigEndian.AppendUint32(rd, uint32(now))
	rd = binary.BigEndian.AppendUint16(rd, fudge)
	rd = binary.BigEndian.AppendUint16(rd, uint16(len(mac)))
	rd = append(rd, mac...)
	rd = append(rd, msg[0:2]...) // original ID
	rd = binary.BigEndian.AppendUint16(rd, 0)
	rd = binary.BigEndian.AppendUint16(rd, 0)
	out := append([]byte(nil), msg...)
	out = append(out, acmedns.NameWire(keyName)...)
	out = binary.BigEndian.AppendUint16(out, 250)
	out = binary.BigEndian.AppendUint16(out, 255)
	out = binary.BigEndian.AppendUint32(out, 0)
	out = binary.BigEndian.AppendUint16(out, uint16(len(rd)))
	out = append(out, rd...)
	binary.BigEndian.PutUint16(out[10:12], binary.BigEndian.Uint16(out[10:12])+1)
	return out
}
