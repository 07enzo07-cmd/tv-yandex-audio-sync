//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"syscall"
	"unsafe"
)

const (
	ioctlSIOCSIWPOWER = 0x8B2C

	netlinkGeneric       = 16
	genlIDCtrl           = 0x10
	ctrlCmdGetFamily     = 3
	ctrlAttrFamilyID     = 1
	ctrlAttrFamilyName   = 2
	nl80211CmdSetPS      = 61
	nl80211CmdGetPS      = 62
	nl80211AttrIfIndex   = 3
	nl80211AttrPSState   = 93
	nl80211PSDisabled    = 0
	nl80211PSEnabled     = 1
)

type wextIwParam struct {
	Value    int32
	Fixed    uint8
	Disabled uint8
	Flags    uint16
}

type wextIwReq struct {
	Name  [16]byte
	Param wextIwParam
	Pad   [8]byte
}

func nlAlign4(n int) int { return (n + 3) &^ 3 }

func nlPutAttr(buf []byte, typ uint16, payload []byte) []byte {
	l := 4 + len(payload)
	b := make([]byte, nlAlign4(l))
	binary.LittleEndian.PutUint16(b[0:2], uint16(l))
	binary.LittleEndian.PutUint16(b[2:4], typ)
	copy(b[4:], payload)
	return append(buf, b...)
}

func nlParseAttrs(b []byte) map[uint16][]byte {
	m := map[uint16][]byte{}
	for len(b) >= 4 {
		l := int(binary.LittleEndian.Uint16(b[0:2]))
		t := binary.LittleEndian.Uint16(b[2:4])
		if l < 4 || l > len(b) {
			break
		}
		m[t&0x3fff] = b[4:l]
		step := nlAlign4(l)
		if step > len(b) {
			break
		}
		b = b[step:]
	}
	return m
}

func nlRoundTrip(fd int, nlType, flags uint16, genlCmd uint8, attrs []byte) ([]byte, error) {
	total := 16 + 4 + len(attrs)
	msg := make([]byte, total)
	binary.LittleEndian.PutUint32(msg[0:4], uint32(total))
	binary.LittleEndian.PutUint16(msg[4:6], nlType)
	binary.LittleEndian.PutUint16(msg[6:8], flags)
	binary.LittleEndian.PutUint32(msg[8:12], 1)
	binary.LittleEndian.PutUint32(msg[12:16], uint32(os.Getpid()))
	msg[16] = genlCmd
	msg[17] = 1
	copy(msg[20:], attrs)
	if err := syscall.Sendto(fd, msg, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return nil, err
	}
	resp := make([]byte, 8192)
	n, _, err := syscall.Recvfrom(fd, resp, 0)
	if err != nil {
		return nil, err
	}
	return resp[:n], nil
}

func nlSetPowerSave(fd int, famID uint16, ifIndex int, psState uint32) error {
	idx := make([]byte, 4)
	binary.LittleEndian.PutUint32(idx, uint32(ifIndex))
	ps := make([]byte, 4)
	binary.LittleEndian.PutUint32(ps, psState)
	attrs := nlPutAttr(nil, nl80211AttrIfIndex, idx)
	attrs = nlPutAttr(attrs, nl80211AttrPSState, ps)
	resp, err := nlRoundTrip(fd, famID, syscall.NLM_F_REQUEST|syscall.NLM_F_ACK, nl80211CmdSetPS, attrs)
	if err != nil {
		return err
	}
	if len(resp) >= 20 && binary.LittleEndian.Uint16(resp[4:6]) == syscall.NLMSG_ERROR {
		if ec := int32(binary.LittleEndian.Uint32(resp[16:20])); ec != 0 {
			return fmt.Errorf("nl80211 set_power_save(%d) errno=%d", psState, ec)
		}
	}
	return nil
}

// disableWifiPowerSave forces cfg80211 to invoke set_power_mgmt(false) into the
// Wi-Fi firmware (sprdwl_ng on Station Mini 2 ships with power_save_switch=2 in INI,
// so toggling 1 -> 0 ensures WIFI_CMD_POWER_SAVE(off) actually reaches firmware).
func disableWifiPowerSave(iface string) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return
	}

	nlOK := false
	if fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, netlinkGeneric); err == nil {
		defer syscall.Close(fd)
		if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err == nil {
			attrs := nlPutAttr(nil, ctrlAttrFamilyName, append([]byte("nl80211"), 0))
			if resp, err := nlRoundTrip(fd, genlIDCtrl, syscall.NLM_F_REQUEST, ctrlCmdGetFamily, attrs); err == nil && len(resp) >= 20 && binary.LittleEndian.Uint16(resp[4:6]) != syscall.NLMSG_ERROR {
				if fidBytes, ok := nlParseAttrs(resp[20:])[ctrlAttrFamilyID]; ok && len(fidBytes) >= 2 {
					famID := binary.LittleEndian.Uint16(fidBytes)
					_ = nlSetPowerSave(fd, famID, ifi.Index, nl80211PSEnabled)
					if err := nlSetPowerSave(fd, famID, ifi.Index, nl80211PSDisabled); err == nil {
						nlOK = true
					}
				}
			}
		}
	}

	wextOK := false
	if fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0); err == nil {
		defer syscall.Close(fd)
		var req wextIwReq
		copy(req.Name[:], iface)
		req.Param.Disabled = 1
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlSIOCSIWPOWER, uintptr(unsafe.Pointer(&req))); errno == 0 {
			wextOK = true
		}
	}

	fmt.Fprintf(os.Stderr, "[wifi-ps] %s power_save disabled (nl80211=%t wext=%t)\n", iface, nlOK, wextOK)
}
