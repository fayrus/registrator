package kvutil

import (
	"net"
	"strconv"
	"strings"

	"github.com/fayrus/registrator/internal/bridge"
)

func ServiceFromKV(prefix, key, value string) (*bridge.Service, bool) {
	if !strings.HasPrefix(key, prefix) {
		return nil, false
	}
	relativeKey := strings.TrimPrefix(key, prefix)
	// Generated IDs (host:container:port), the only ones cleanup acts on, never contain "/"; names may.
	slash := strings.LastIndex(relativeKey, "/")
	if slash <= 0 || slash == len(relativeKey)-1 {
		return nil, false
	}
	name, id := relativeKey[:slash], relativeKey[slash+1:]
	host, portText, err := net.SplitHostPort(value)
	if err != nil {
		return nil, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, false
	}
	return &bridge.Service{
		Name: name,
		ID:   id,
		IP:   host,
		Port: port,
	}, true
}
