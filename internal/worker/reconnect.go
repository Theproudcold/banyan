package worker

import (
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"banyan/internal/protocol"
	"banyan/internal/ws"
)

// ConnectionStatus excludes addresses, credentials and remote-supplied free text.
type ConnectionStatus struct {
	Connected  bool
	Stopped    bool
	LastReason string
	Retries    uint64
	NextRetry  time.Time
}

func (w *Worker) ConnectionStatus() ConnectionStatus {
	if v := w.connection.Load(); v != nil {
		return *v
	}
	return ConnectionStatus{}
}

func reconnectPolicy(err error, backoff time.Duration) (string, time.Duration) {
	delay := backoff/2 + rand.N(backoff/2)
	var handshake *ws.HandshakeError
	var closed *ws.CloseError
	switch {
	case errors.Is(err, protocol.ErrVersion):
		return "协议不兼容，请升级主机或副机", 0
	case errors.As(err, &handshake):
		switch handshake.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "认证失败，请更新凭据", max(time.Minute+delay, handshake.RetryAfter)
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return "主机限流或维护中", handshake.RetryAfter + delay
		}
	case errors.As(err, &closed):
		switch closed.Code {
		case ws.CloseRevoked:
			return "凭据已吊销或轮换，请重新配对", 0
		case ws.CloseReplaced:
			return "设备身份冲突，请检查重复运行的副机", 0
		case ws.CloseIncompatible:
			return "协议不兼容，请升级主机或副机", 0
		case ws.CloseMaintenance:
			return "主机维护中", delay
		case ws.CloseOverload:
			return "主机繁忙", delay
		}
	}
	return "网络连接中断", delay
}
