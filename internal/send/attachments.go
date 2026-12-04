package send

import (
	"bytes"
	"path"
	"strings"
)

// blockedExtensions are the file types SkyMail does not send: the union of
// Gmail's blocked list and the default common attachment filter of
// Exchange Online Protection (which would quarantine them anyway; refusing
// here says why at once instead of an NDR later).
var blockedExtensions = map[string]bool{}

func init() {
	for _, ext := range strings.Fields(`
		ace ade adp ani apk app appx appxbundle arj bat cab chm cmd com cpl deb dex
		diagcab diagcfg diagpkg dll dmg docm elf ex ex_ exe hta img ins iso isp jar
		jnlp js jse kext lha lib library lnk lzh macho mde mjs msc msi msix
		msixbundle msp mst nsh pif ppa ppam ps1 reg rev scf scr sct shb sys uif vb
		vbe vbs vhd vhdx vxd wsc wsf wsh xll xz z`) {
		blockedExtensions["."+ext] = true
	}
}

// executableMagic are the first bytes of programs: Windows (MZ), Linux
// (ELF), macOS (Mach-O, 32 and 64 bit, both byte orders, and fat
// binaries, which share theirs with Java classes).
var executableMagic = [][]byte{
	[]byte("MZ"),
	[]byte("\x7fELF"),
	{0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf},
	{0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe},
	{0xca, 0xfe, 0xba, 0xbe},
}

// Blocked says an attachment is not sent: its name's last extension is on
// the list (case aside), or its content starts as a program does, whatever
// its name. Archives are not opened: Exchange Online Protection scans
// every outgoing message for malware.
func Blocked(name string, data []byte) bool {
	if blockedExtensions[strings.ToLower(path.Ext(name))] {
		return true
	}
	for _, magic := range executableMagic {
		if bytes.HasPrefix(data, magic) {
			return true
		}
	}
	return false
}
