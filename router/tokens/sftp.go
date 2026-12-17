package tokens

import (
	"github.com/gbrlsnchs/jwt/v3"
)

// SftpTunnel is the scope of the tokens the Panel issues for SFTP sessions that come
// through the gateway (the node's own SFTP port is not reachable on a tunnel node).
const SftpTunnel = JwtScope("sftp")

// SftpPayload lets the gateway open one SFTP session for a user on a server, with the
// permissions the Panel checked when the user signed in.
type SftpPayload struct {
	jwt.Payload
	Scoped

	ServerUuid  string   `json:"server_uuid"`
	UserUuid    string   `json:"user_uuid"`
	Permissions []string `json:"permissions"`
	RemoteIP    string   `json:"ip"`
	UniqueId    string   `json:"unique_id"`
}

func (p *SftpPayload) GetPayload() *jwt.Payload {
	return &p.Payload
}

// IsUniqueRequest makes the token good for one session.
func (p *SftpPayload) IsUniqueRequest() bool {
	return getTokenStore().IsValidTokenUntil(p.UniqueId, p.ExpirationTime)
}

// Denylisted returns true if this token was issued before the user's access to the
// server was revoked.
func (p *SftpPayload) Denylisted() bool {
	return isDenylisted(&p.Payload, p.ServerUuid, p.UserUuid)
}
