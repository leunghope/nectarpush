package auth

// Logout implements POST /api/auth/logout.
//
// Node's logout handler is cookie-only: it calls res.clearCookie and returns
// {message: '已登出'}. There is no session table and no server-side revocation,
// so the service has nothing to persist — the session keeps working for anyone
// who copies the cookie value, exactly as it does today. The method exists so
// the handler speaks to the module instead of hard-coding the text, and so the
// absence of side effects is documented rather than implied.
func (s *Service) Logout() string {
	return msgLoggedOut
}

// msgLoggedOut is the logout response body Node returns.
const msgLoggedOut = "已登出"
