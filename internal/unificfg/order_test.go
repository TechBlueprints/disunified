package unificfg

import (
	"slices"
	"strings"
	"testing"
)

func TestNameServersKeepTheirOrder(t *testing.T) {
	c := Parse("netconf.1.ip=192.0.2.5\nresolv.nameserver.2.ip=192.0.2.10\nresolv.nameserver.1.ip=192.0.2.9\n")
	if want := []string{"192.0.2.9", "192.0.2.10"}; !slices.Equal(c.Address.DNS, want) {
		t.Errorf("DNS = %v, want %v", c.Address.DNS, want)
	}
}

func TestSetAdoptKeyIsRedacted(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	out, secrets := RedactJSON([]byte(`{"_type":"cmd","cmd":"set-adopt","key":"` + key + `","uri":"http://192.0.2.1:8080/inform"}`))
	if strings.Contains(string(out), key) || !slices.Contains(secrets, key) {
		t.Errorf("the set-adopt key is not treated as a secret: %s %v", out, secrets)
	}
}

func TestIPv6SyslogHostKeepsItsPort(t *testing.T) {
	c := Parse("syslog.remote.status=enabled\nsyslog.remote.ip=2001:db8::5\nsyslog.remote.port=1514\n")
	if want := []string{"[2001:db8::5]:1514"}; !slices.Equal(c.SyslogHosts, want) {
		t.Errorf("hosts = %v, want %v", c.SyslogHosts, want)
	}
}
