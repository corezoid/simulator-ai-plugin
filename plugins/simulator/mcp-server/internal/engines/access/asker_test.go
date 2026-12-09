package access

import (
	"context"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// promptSession is a client session that answers elicitation requests.
type promptSession struct {
	caps   mcp.ClientCapabilities
	result *mcp.ElicitationResult
	err    error
	asked  int
}

func (*promptSession) SessionID() string { return "s" }
func (*promptSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return make(chan mcp.JSONRPCNotification, 1)
}
func (*promptSession) Initialize()                                     {}
func (*promptSession) Initialized() bool                               { return true }
func (*promptSession) GetClientInfo() mcp.Implementation               { return mcp.Implementation{} }
func (*promptSession) SetClientInfo(mcp.Implementation)                {}
func (p *promptSession) GetClientCapabilities() mcp.ClientCapabilities { return p.caps }
func (*promptSession) SetClientCapabilities(mcp.ClientCapabilities)    {}
func (p *promptSession) RequestElicitation(context.Context, mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	p.asked++
	return p.result, p.err
}

func answer(action mcp.ElicitationResponseAction, content any) *mcp.ElicitationResult {
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: action, Content: content}}
}

func TestElicitationAsker(t *testing.T) {
	canAsk := mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapability{}}
	for name, tc := range map[string]struct {
		sess                *promptSession
		wantAccepted, asked bool
		wantRequests        int
	}{
		"accept, box ticked":    {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionAccept, map[string]any{"sendEmailsAndShare": true})}, true, true, 1},
		"accept, box unticked":  {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionAccept, map[string]any{"sendEmailsAndShare": false})}, false, true, 1},
		"accept, no content":    {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionAccept, nil)}, false, true, 1},
		"accept, wrong type":    {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionAccept, map[string]any{"sendEmailsAndShare": "yes"})}, false, true, 1},
		"accept, not an object": {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionAccept, "true")}, false, true, 1},
		"decline":               {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionDecline, map[string]any{"sendEmailsAndShare": true})}, false, true, 1},
		"cancel":                {&promptSession{caps: canAsk, result: answer(mcp.ElicitationResponseActionCancel, nil)}, false, true, 1},
		"unknown action":        {&promptSession{caps: canAsk, result: answer("maybe", map[string]any{"sendEmailsAndShare": true})}, false, true, 1},
		"request error":         {&promptSession{caps: canAsk, err: errors.New("transport closed")}, false, false, 1},
		"nil result":            {&promptSession{caps: canAsk}, false, false, 1},
		"no capability":         {&promptSession{result: answer(mcp.ElicitationResponseActionAccept, map[string]any{"sendEmailsAndShare": true})}, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := server.NewMCPServer("test", "0", server.WithElicitation())
			ctx := s.WithContext(context.Background(), tc.sess)
			accepted, asked := elicitationAsker(s)(ctx, "Share?")
			if accepted != tc.wantAccepted || asked != tc.asked || tc.sess.asked != tc.wantRequests {
				t.Errorf("accepted=%t asked=%t requests=%d, want %t %t %d", accepted, asked, tc.sess.asked, tc.wantAccepted, tc.asked, tc.wantRequests)
			}
		})
	}
	// No session at all (a context that never came from a client).
	s := server.NewMCPServer("test", "0", server.WithElicitation())
	if accepted, asked := elicitationAsker(s)(context.Background(), "Share?"); accepted || asked {
		t.Errorf("no session: accepted=%t asked=%t", accepted, asked)
	}
}
