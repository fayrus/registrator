package bridge

import (
	"testing"

	dockerapi "github.com/fsouza/go-dockerclient"
	"github.com/stretchr/testify/assert"
)

func configWithEnv(env ...string) *dockerapi.Config {
	return &dockerapi.Config{Env: env}
}

func TestEscapedComma(t *testing.T) {
	cases := []struct {
		Tag      string
		Expected []string
	}{
		{
			Tag:      "",
			Expected: []string{},
		},
		{
			Tag:      "foobar",
			Expected: []string{"foobar"},
		},
		{
			Tag:      "foo,bar",
			Expected: []string{"foo", "bar"},
		},
		{
			Tag:      "foo\\,bar",
			Expected: []string{"foo,bar"},
		},
		{
			Tag:      "foo,bar\\,baz",
			Expected: []string{"foo", "bar,baz"},
		},
		{
			Tag:      "\\,foobar\\,",
			Expected: []string{",foobar,"},
		},
		{
			Tag:      ",,,,foo,,,bar,,,",
			Expected: []string{"foo", "bar"},
		},
		{
			Tag:      ",,,,",
			Expected: []string{},
		},
		{
			Tag:      ",,\\,,",
			Expected: []string{","},
		},
		{
			Tag:      "a,b,c",
			Expected: []string{"a", "b", "c"},
		},
		{
			Tag:      "first,key=v1\\,v2,last",
			Expected: []string{"first", "key=v1,v2", "last"},
		},
		{
			Tag:      "a\\,,b",
			Expected: []string{"a,", "b"},
		},
	}

	for _, c := range cases {
		assert.Equal(t, c.Expected, parseEscapedComma(c.Tag), "tag %q", c.Tag)
	}
}

func TestServiceMetaData_Generic(t *testing.T) {
	cfg := configWithEnv("SERVICE_NAME=web", "SERVICE_TAGS=a,b")
	meta, _ := serviceMetaData(cfg, "8080", "tcp")
	assert.Equal(t, "web", meta["name"])
	assert.Equal(t, "a,b", meta["tags"])
}

func TestServiceMetaData_PortSpecific(t *testing.T) {
	cfg := configWithEnv("SERVICE_8080_NAME=api", "SERVICE_9000_NAME=other")
	meta, fromPort := serviceMetaData(cfg, "8080", "tcp")
	assert.Equal(t, "api", meta["name"])
	assert.True(t, fromPort["name"])
	_, hasOther := meta["9000_name"]
	assert.False(t, hasOther)
}

func TestServiceMetaData_ProtocolSpecific_Match(t *testing.T) {
	cfg := configWithEnv("SERVICE_8080_tcp_NAME=tcp-svc")
	meta, fromPort := serviceMetaData(cfg, "8080", "tcp")
	assert.Equal(t, "tcp-svc", meta["name"])
	assert.True(t, fromPort["name"])
}

func TestServiceMetaData_ProtocolSpecific_NoMatch(t *testing.T) {
	cfg := configWithEnv("SERVICE_8080_tcp_NAME=tcp-svc")
	meta, _ := serviceMetaData(cfg, "8080", "udp")
	_, exists := meta["name"]
	assert.False(t, exists)
}

func TestServiceMetaData_ProtocolSpecific_OverridesGeneric(t *testing.T) {
	// Protocol-specific takes precedence over port-generic for same port
	cfg := configWithEnv("SERVICE_8080_NAME=generic", "SERVICE_8080_tcp_NAME=specific")
	meta, _ := serviceMetaData(cfg, "8080", "tcp")
	assert.Equal(t, "specific", meta["name"])
}

func TestPortInRange(t *testing.T) {
	assert.True(t, portInRange("100-200", "100"))
	assert.True(t, portInRange("100-200", "150"))
	assert.True(t, portInRange("100-200", "200"))
	assert.False(t, portInRange("100-200", "99"))
	assert.False(t, portInRange("100-200", "201"))
	assert.False(t, portInRange("100", "100"))
	assert.False(t, portInRange("abc-def", "100"))
}

func TestServiceMetaData_PortRange_Match(t *testing.T) {
	cfg := configWithEnv("SERVICE_10000-20000_IGNORE=true")
	meta, _ := serviceMetaData(cfg, "15000", "udp")
	assert.Equal(t, "true", meta["ignore"])
}

func TestServiceMetaData_PortRange_NoMatch(t *testing.T) {
	cfg := configWithEnv("SERVICE_10000-20000_IGNORE=true")
	meta, _ := serviceMetaData(cfg, "9999", "udp")
	_, exists := meta["ignore"]
	assert.False(t, exists)
}

func TestServiceMetaData_PortRange_BoundaryPorts(t *testing.T) {
	cfg := configWithEnv("SERVICE_10000-20000_NAME=rtp")
	metaLo, _ := serviceMetaData(cfg, "10000", "udp")
	metaHi, _ := serviceMetaData(cfg, "20000", "udp")
	assert.Equal(t, "rtp", metaLo["name"])
	assert.Equal(t, "rtp", metaHi["name"])
}

func TestShortID(t *testing.T) {
	cases := []struct {
		name string
		id   string
		want string
	}{
		{"empty", "", ""},
		{"short name", "db", "db"},
		{"exactly 12", "abcdef123456", "abcdef123456"},
		{"full id", "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", "abcdef123456"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, shortID(c.id))
		})
	}
}
