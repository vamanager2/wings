package nodeupdate

// PublicKey is the release signing key (Ed25519, base64). Its private half is kept on
// the machine that builds releases, outside the repository; see cmd/vamanager2-release.
// Builds without a key refuse every update.
const PublicKey = "EllTcAlYfpNSJPXpAExOY3xPAomd7lTCF0menAcVW+U="
