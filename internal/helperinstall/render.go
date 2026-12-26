package helperinstall

import (
	"bytes"
	"encoding/xml"
)

// RenderSystemdService returns the inert unit. Policy values never enter it.
// Install does not enable the unit and does not create a .wants symlink.
func RenderSystemdService() []byte {
	return []byte(`[Unit]
Description=genv privileged update helper
Documentation=https://github.com/ks1686/genv/issues/248
ConditionPathExists=/etc/genv/updates-policy.json

[Service]
Type=simple
User=root
ExecStart=/usr/local/libexec/genv-updates-helper updates helper serve --policy /etc/genv/updates-policy.json
UMask=0022
# Stopping waits for a running package transaction and never kills it.
KillMode=process
TimeoutStopSec=1800
RuntimeDirectory=genv-updates-helper
RuntimeDirectoryMode=0755
PrivateTmp=yes
Environment=PATH=/usr/sbin:/usr/bin:/sbin:/bin
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`)
}

// RenderLaunchdPlist returns the launchd plist. Disabled is true so launchd
// does not start the job. A later enable step is what reverses that.
func RenderLaunchdPlist() []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	writeKey(&b, "Label")
	writeString(&b, "genv.updates-helper")
	writeKey(&b, "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range []string{
		"/Library/PrivilegedHelperTools/genv-updates-helper",
		"updates",
		"helper",
		"serve",
		"--policy",
		"/Library/Application Support/genv/updates-policy.json",
	} {
		writeString(&b, arg)
	}
	b.WriteString("\t</array>\n")
	writeKey(&b, "UserName")
	writeString(&b, "root")
	writeKey(&b, "Umask")
	b.WriteString("\t<integer>18</integer>\n") // 0022, for files that updates create
	// Stopping waits for a running update.
	writeKey(&b, "ExitTimeOut")
	b.WriteString("\t<integer>1800</integer>\n")
	writeKey(&b, "KeepAlive")
	b.WriteString("\t<true/>\n")
	writeKey(&b, "RunAtLoad")
	b.WriteString("\t<true/>\n")
	writeKey(&b, "Disabled")
	b.WriteString("\t<true/>\n")
	writeKey(&b, "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	writeKey(&b, "PATH")
	writeString(&b, "/usr/sbin:/usr/bin:/sbin:/bin")
	b.WriteString("\t</dict>\n")
	writeKey(&b, "StandardErrorPath")
	writeString(&b, "/var/log/genv/updates-helper.stderr.log")
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func writeKey(b *bytes.Buffer, key string) {
	b.WriteString("\t<key>")
	xmlEscape(b, key)
	b.WriteString("</key>\n")
}

func writeString(b *bytes.Buffer, s string) {
	b.WriteString("\t<string>")
	xmlEscape(b, s)
	b.WriteString("</string>\n")
}

func xmlEscape(b *bytes.Buffer, s string) {
	var esc bytes.Buffer
	_ = xml.EscapeText(&esc, []byte(s))
	b.Write(esc.Bytes())
}
