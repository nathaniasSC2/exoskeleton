package tools

import (
	"fmt"
	"net"
	"path"
	"regexp"
	"strings"
)

// ShellRisk says why a shell command would wait for the person's yes in a
// turn that read untrusted content, or "" when it can run. It's a small deny
// list, not a sandbox: commands that stay on the box run freely, and what's
// held is what an injected instruction would be after (see gate.go). A
// harmless match (a chmod +x, reading the firewall rules) only costs a yes.
func ShellRisk(cmd string) string {
	bare := blankQuotes(cmd)
	for _, r := range ShellRules {
		if (r.Bare && r.Re.MatchString(bare)) || (!r.Bare && r.Re.MatchString(cmd)) {
			return r.Why
		}
	}
	for _, seg := range segments(cmd) {
		if why := rmRisk(seg); why != "" {
			return why
		}
		if why := sendRisk(seg); why != "" {
			return why
		}
	}
	return ""
}

// ShellRule is one deny pattern. A deployment adds its own (its upload
// scripts, say) by appending to ShellRules.
type ShellRule struct {
	Re   *regexp.Regexp
	Why  string
	Bare bool // match outside quoted text only (a pitch title that says "& env vars")
}

// blankQuotes blanks what's inside quotes, keeping the quotes.
func blankQuotes(s string) string {
	b := []rune(s)
	var q rune
	for i, r := range b {
		switch {
		case q == 0 && (r == '\'' || r == '"'):
			q = r
		case q != 0 && r == q && (q == '\'' || b[i-1] != '\\'):
			q = 0
		case q != 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// word matches names as whole words anywhere (for names that only ever mean
// the command); command matches them where a command starts, for names that
// are also ordinary words (env, mail, passwd).
func word(names string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[\s;&|(` + "`" + `])(` + names + `)($|[\s;&|)])`)
}

func command(names string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[;&|(` + "`" + `\n]|\b(sudo|xargs|then|do|else|nohup|exec|time)\s)\s*(` + names + `)($|[\s;&|)])`)
}

const secretWhy = "touches a secret (env file, token, key or password)"

// secretRules match paths and commands that read secrets.
var secretRules = []ShellRule{
	{regexp.MustCompile(`(?i)(^|[\s'"=<:])(/etc/\S*env|\S*\.env)($|[\s'";|&)>:])`), secretWhy, false},
	{regexp.MustCompile(`(?i)(^|[\s'"=<])[~./][^\s'"]*(secret|token|credential|passw|api[_-]?key|private[_-]?key)`), secretWhy, false},
	{regexp.MustCompile(`(?i)[\w.-]*(secret|token|credential|passw)[\w.-]*\.(json|txt|ya?ml|toml|ini|conf|cfg|key|pem)\b`), secretWhy, false},
	{regexp.MustCompile(`(?i)[\w-]\.(pem|key|p12|pfx|keystore)\b|\bid_(rsa|ed25519|ecdsa|dsa)\b|\.netrc\b|\.git-credentials\b|/etc/g?shadow\b|\.ssh/|/proc/[^\s/]+/environ\b`), secretWhy, false},
}

var ShellRules = append(append([]ShellRule{}, secretRules...),
	ShellRule{word(`printenv`), "prints the environment, which holds secrets", false},
	ShellRule{command(`env`), "prints the environment, which holds secrets", true},
	ShellRule{regexp.MustCompile(`(?i)docker\s+exec\s[^;&|]*\s(printenv|env)($|[\s;&|)])`), "prints a container's environment, which holds secrets", false},
	ShellRule{regexp.MustCompile(`(?i)\bdocker(-|\s+)compose\b[^;&|]*\bconfig\b|\bsystemctl\s+show\b[^;&|]*environment`), "prints configuration with secrets filled in", false},
	// Who can get in.
	ShellRule{word(`visudo|usermod|useradd|userdel|adduser|deluser|groupadd|groupmod|gpasswd|chpasswd|chmod|chown|chgrp|setfacl|ssh-copy-id|iptables|ip6tables|firewall-cmd`), "changes permissions, accounts or the firewall", false},
	ShellRule{command(`passwd|nft`), "changes passwords or the firewall", true},
	ShellRule{regexp.MustCompile(`(?i)sudoers|authorized_keys|sshd_config|/etc/ssh/|/etc/pam\.d`), "touches sudo, ssh or login settings", false},
	ShellRule{regexp.MustCompile(`(?i)\bufw\s+(allow|deny|reject|limit|delete|insert|enable|disable|reset|default|route|reload|--force)\b`), "changes the firewall", false},
	ShellRule{regexp.MustCompile(`(?i)\btailscale\s+(serve|funnel|up|set|down|logout|login|cert)\b`), "changes tailscale exposure", false},
	ShellRule{regexp.MustCompile(`(?i)\bsystemctl\s+(stop|disable|mask)\s+[^;&|]*(tailscale|ufw|ssh|fail2ban|apparmor)`), "turns off a security service", false},
	ShellRule{word(`ngrok|cloudflared|localtunnel`), "opens a public tunnel to the box", false},
	ShellRule{command(`lt|bore`), "opens a public tunnel to the box", true},
	ShellRule{regexp.MustCompile(`(?i)\b(nc|ncat|netcat)\s+[^;&|]*-\w*l|\bsocat\b[^;&|]*listen`), "opens a listening port", false},
	// Deleting data.
	ShellRule{word(`shred|wipefs|mkfs(\.\w+)?`), "destroys data", false},
	ShellRule{command(`truncate`), "truncates files", true},
	ShellRule{regexp.MustCompile(`(?i)\bdd\s[^;&|]*\bof=/dev/`), "writes over a disk", false},
	ShellRule{regexp.MustCompile(`(?i)\bfind\s[^;&|]*\s-delete\b`), "deletes files", false},
	ShellRule{regexp.MustCompile(`(?i)\bdocker\s+(volume\s+(rm|remove|prune)|system\s+prune)|\bdocker(-|\s+)compose\b[^;&|]*\bdown\b[^;&|]*\s(-v|--volumes)\b|\bdocker\s+rm\s[^;&|]*-\w*v`), "deletes docker volumes", false},
	ShellRule{regexp.MustCompile(`(?i)\b(restic|borg|rclone|kopia)\b[^;&|]*\b(forget|prune|delete|purge|rmdir|cleanup)\b`), "deletes backups", false},
	ShellRule{regexp.MustCompile(`(?i)\brsync\b[^;&|]*--delete`), "rsync --delete removes files", false},
	ShellRule{regexp.MustCompile(`(?i)\b(drop\s+(table|database)|delete\s+from|truncate\s+table)\b`), "deletes database rows", false},
	ShellRule{regexp.MustCompile(`(^|[^>&2])>\s*['"]?(/srv|/mnt|/media|/var/lib/docker)/`), "overwrites live data", false},
	// Data leaving the box.
	ShellRule{word(`sendmail|msmtp|ssmtp|swaks`), "sends email", false},
	ShellRule{command(`mail|mailx|mutt`), "sends email", true},
	ShellRule{regexp.MustCompile(`(?i)\bgh\s+(gist\s+create|release\s+(create|upload)|(issue|pr)\s+(create|comment|edit|review)|repo\s+(create|edit)\b[^;&|]*(--public|--visibility[ =]public))`), "posts to GitHub or makes something public", false},
	ShellRule{regexp.MustCompile(`(?i)\brclone\s+(copy|copyto|sync|move|moveto|bisync)\b|\baws\s+s3\s+(cp|sync|mv)\b|\bgsutil\s+(cp|rsync|mv)\b|\bs3cmd\s+(put|sync)\b`), "copies files to cloud storage", false},
	ShellRule{regexp.MustCompile(`(?i)requests\.(post|put|patch)\(|urlopen\([^)]*data\s*=|http\.client|aiohttp|fetch\([^)]*method\s*:\s*['"]?(post|put|patch)`), "runs a script that sends data somewhere", false},
	ShellRule{regexp.MustCompile(`(?i)\|\s*(sudo\s+)?(ba|z|da|k)?sh($|[\s;&)])`), "pipes text into a shell", false},
)

// LocalSuffixes are host name endings that count as the box's own networks.
// A deployment adds its tailnet (".tailXXXX.ts.net"); a bare ".ts.net" would
// let in anyone's tailnet, public funnels included.
var LocalSuffixes = []string{".local", ".lan", ".internal", ".localhost", ".home.arpa"}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)} // tailnet addresses

// localHost reports whether a host is the box, the LAN or the tailnet: a
// single-label name (localhost, a container, the box), a private, loopback
// or tailnet address, or a name under LocalSuffixes.
func localHost(h string) bool {
	h = strings.ToLower(strings.Trim(h, "[]"))
	if h == "" {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || cgnat.Contains(ip)
	}
	if !strings.Contains(h, ".") {
		return true
	}
	for _, s := range LocalSuffixes {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// segments splits a command line into its simple commands (at ; & | ( ) `
// and newlines), quotes dropped, so bash -c "..." and $(...) are looked at
// too. This is a deny list: a split in the wrong place only makes a match
// more likely.
func segments(cmd string) []string {
	cmd = strings.NewReplacer(`"`, " ", `'`, " ").Replace(cmd)
	return strings.FieldsFunc(cmd, func(r rune) bool { return strings.ContainsRune(";&|()`\n", r) })
}

// cmdName finds a simple command's name and arguments past assignments and
// wrappers (sudo, timeout, nohup, bash -c...).
var cmdName = regexp.MustCompile(`^\s*(?:\$?\w+=\S*\s+)*(?:(?:sudo(?:\s+-\S+)*|nohup|time|exec|command|timeout\s+\S+|xargs(?:\s+-\S+)*|env(?:\s+\w+=\S*)*|(?:ba|z|da)?sh\s+-\w*c)\s+)*(?:\S*/)?([\w.-]+)\s*(.*)$`)

var protected = []string{"/srv", "/mnt", "/media", "/var/lib/docker", "/opt/stacks", "/opt/apps", "/opt/repos", "/home", "/root", "/etc", "/backup", "/backups"}

// rmRisk holds rm on live data or backups, and any recursive rm outside the temp dirs.
func rmRisk(seg string) string {
	m := cmdName.FindStringSubmatch(seg)
	if m == nil || m[1] != "rm" {
		return ""
	}
	recursive := false
	var paths []string
	for _, w := range strings.Fields(m[2]) {
		switch {
		case w == "--recursive" || (strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.ContainsAny(w, "rR")):
			recursive = true
		case strings.HasPrefix(w, "-"):
		default:
			paths = append(paths, w)
		}
	}
	for _, p := range paths {
		clean := path.Clean(strings.Replace(p, "~", "/home", 1))
		for _, pre := range protected {
			if clean == pre || strings.HasPrefix(clean, pre+"/") {
				return "deletes files under " + pre
			}
		}
		if recursive && !strings.HasPrefix(clean, "/tmp/") && !strings.HasPrefix(clean, "/var/tmp/") {
			return "deletes a folder outside /tmp"
		}
	}
	return ""
}

var (
	urlHost    = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^@/\s'"]*@)?(\[[0-9a-f:.]+\]|[^/\s'":?#]+)`)
	bareHost   = regexp.MustCompile(`(?i)^(localhost|\[[0-9a-f:]+\]|[0-9]{1,3}(?:\.[0-9]{1,3}){3}|[a-z0-9-]+(?:\.[a-z0-9-]+)*)(:\d+)?(/.*)?$`)
	ipv4       = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)
	remoteSpec = regexp.MustCompile(`^(?:[^@\s/]+@)?(\[[0-9a-fA-F:]+\]|[A-Za-z0-9][A-Za-z0-9.-]*):`)
	dotted     = regexp.MustCompile(`(?i)^([0-9]{1,3}(\.[0-9]{1,3}){3}|[a-z0-9-]+(\.[a-z0-9-]+)*\.[a-z]{2,})$`)
)

// sshArg are ssh options that take a value.
var sshArg = map[string]bool{"-p": true, "-i": true, "-l": true, "-o": true, "-F": true, "-J": true, "-L": true, "-R": true, "-D": true,
	"-b": true, "-c": true, "-E": true, "-e": true, "-m": true, "-O": true, "-Q": true, "-S": true, "-W": true, "-w": true, "-B": true, "-I": true}

// sendRisk holds commands that send data to a host off the LAN and tailnet:
// curl/wget uploads and POSTs, scp/rsync/sftp/ssh, and raw sockets.
func sendRisk(seg string) string {
	m := cmdName.FindStringSubmatch(seg)
	if m == nil {
		return ""
	}
	name, ws := m[1], strings.Fields(m[2])
	var hosts []string
	switch name {
	case "curl", "wget":
		if !sends(name, ws) {
			return ""
		}
		for _, h := range urlHost.FindAllStringSubmatch(m[2], -1) {
			hosts = append(hosts, h[1])
		}
		for _, w := range ws {
			if strings.Contains(w, "://") || strings.HasPrefix(w, "-") {
				continue
			}
			if b := bareHost.FindStringSubmatch(w); b != nil && (b[2] != "" || b[3] != "" || b[1] == "localhost" || ipv4.MatchString(b[1])) {
				hosts = append(hosts, b[1])
			}
		}
		if len(hosts) == 0 {
			return "sends data with " + name + " to a host it can't tell is on the box's networks"
		}
	case "scp", "rsync", "sftp":
		for _, w := range ws {
			if strings.Contains(w, "://") {
				for _, h := range urlHost.FindAllStringSubmatch(w, -1) {
					hosts = append(hosts, h[1])
				}
			} else if r := remoteSpec.FindStringSubmatch(w); r != nil && !strings.HasPrefix(w, "-") {
				hosts = append(hosts, r[1])
			}
		}
		if name == "sftp" && len(ws) > 0 { // sftp [user@]host
			last := ws[len(ws)-1]
			hosts = append(hosts, last[strings.LastIndex(last, "@")+1:])
		}
	case "ssh":
		for i := 0; i < len(ws); i++ {
			w := ws[i]
			if sshArg[w] {
				if w == "-J" && i+1 < len(ws) {
					hosts = append(hosts, hostOf(ws[i+1]))
				}
				i++
				continue
			}
			if strings.HasPrefix(w, "-") {
				continue
			}
			hosts = append(hosts, hostOf(w))
			if rest := strings.Join(ws[i+1:], " "); rest != "" { // the remote command runs on that host
				if why := ShellRisk(rest); why != "" && localHost(hostOf(w)) {
					return why
				}
			}
			break
		}
	case "nc", "ncat", "netcat", "socat", "telnet", "ftp", "lftp", "tftp":
		for _, w := range ws {
			for _, part := range strings.Split(w, ":") { // socat TCP:host:port
				if dotted.MatchString(part) {
					hosts = append(hosts, part)
				}
			}
		}
	default:
		return ""
	}
	for _, h := range hosts {
		if !localHost(h) {
			return fmt.Sprintf("sends data off the box (%s to %s)", name, h)
		}
	}
	return ""
}

// hostOf is the host in [user@]host[:path].
func hostOf(w string) string {
	w = w[strings.LastIndex(w, "@")+1:]
	if i := strings.Index(w, ":"); i > 0 && !strings.HasPrefix(w, "[") {
		w = w[:i]
	}
	return w
}

// sends reports whether a curl or wget call uploads or posts (rather than reads).
func sends(name string, ws []string) bool {
	for i, w := range ws {
		lw := strings.ToLower(w)
		if name == "wget" {
			if strings.HasPrefix(lw, "--post-") || strings.HasPrefix(lw, "--body-") ||
				(strings.HasPrefix(lw, "--method") && !strings.Contains(lw, "get") && !strings.Contains(lw, "head")) {
				return true
			}
			continue
		}
		switch {
		case strings.HasPrefix(lw, "--data") || strings.HasPrefix(lw, "--form") || lw == "--json" || lw == "--upload-file":
			return true
		case w == "-X" || lw == "--request":
			if i+1 < len(ws) && !strings.EqualFold(ws[i+1], "GET") && !strings.EqualFold(ws[i+1], "HEAD") {
				return true
			}
		case strings.HasPrefix(w, "-X") && len(w) > 2:
			if m := strings.ToUpper(w[2:]); m != "GET" && m != "HEAD" {
				return true
			}
		case strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--"):
			// -d, -F, -T alone or in a cluster (-sSd), unless an option that
			// takes a value comes first in the cluster (-o, -H...)
			short := w[1:]
			if j := strings.IndexAny(short, "dFT"); j >= 0 && !strings.ContainsAny(short[:j], "HoAeuUwKbcEXrmy") {
				return true
			}
		}
	}
	return false
}

// SecretPath reports whether a file path looks like a secret (env file, key, token).
func SecretPath(p string) bool {
	for _, r := range secretRules {
		if r.Re.MatchString(" " + p) {
			return true
		}
	}
	return false
}
