package server_test

import (
	"regexp"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestServerAgent_4161: the default agent begins as the Java driver demands, has the form of
// a version that the .NET and JavaScript drivers parse, and names GoGraph; the host may
// choose another one.
func TestServerAgent_4161(t *testing.T) {
	testfw.Begin(t)
	agentOf := func(opts server.Options) string {
		c := newBoltTestClient(t, startTestServer(t, opts))
		defer c.close(t)
		c.negotiateVersion(t, 5, 6)
		c.sendRequest(t, &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}})
		agent, _ := c.recvSuccess(t).Metadata["server"].(string)
		return agent
	}
	def := agentOf(server.Options{})
	if def != server.DefaultServerAgent {
		t.Errorf("agent = %q, want %q", def, server.DefaultServerAgent)
	}
	// server-version.js of the JavaScript driver, with the product Java wants.
	if !regexp.MustCompile(`^Neo4j/(\d+)\.(\d+)\.?(\d*)(\.|-|\+)?([0-9A-Za-z-.]*)?$`).MatchString(def) ||
		!regexp.MustCompile(`GoGraph`).MatchString(def) {
		t.Errorf("the default agent %q does not fit the drivers, or does not name GoGraph", def)
	}
	if got := agentOf(server.Options{ServerAgent: "Other/2.0"}); got != "Other/2.0" {
		t.Errorf("agent = %q, want the one of the host", got)
	}
}
