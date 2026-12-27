package conn

import (
	"context"
	"maps"
	"testing"
)

func TestMongoRole(t *testing.T) {
	cases := []struct {
		primary, secondary, arbiter bool
		setName, want               string
	}{
		{false, false, false, "", "standalone"},
		{true, false, false, "", "standalone"}, // no set name -> standalone even if writable
		{true, false, false, "rs0", "primary"},
		{false, true, false, "rs0", "secondary"},
		{false, false, true, "rs0", "arbiter"},
		{false, false, false, "rs0", "unknown"},
	}
	for _, c := range cases {
		if got := mongoRole(c.primary, c.secondary, c.arbiter, c.setName); got != c.want {
			t.Errorf("mongoRole(%v,%v,%v,%q) = %q, want %q", c.primary, c.secondary, c.arbiter, c.setName, got, c.want)
		}
	}
}

// TestMongoTopologyNeedsAnAnswer pins that a node whose hello and isMaster both
// failed after the ping reports no role. The zero reply used to read as a
// standalone, so `expect: {role: {op: "==", value: standalone}}` passed and any
// other expected role failed with a role the server never reported.
func TestMongoTopologyNeedsAnAnswer(t *testing.T) {
	secondary := mongoHello{Secondary: true, SetName: "rs0"}
	for name, tc := range map[string]struct {
		replies map[string]mongoHello
		want    map[string]string
	}{
		"hello":           {map[string]mongoHello{"hello": secondary}, map[string]string{"role": "secondary", "set_name": "rs0", "read_only": "false"}},
		"legacy isMaster": {map[string]mongoHello{"isMaster": secondary}, map[string]string{"role": "secondary", "set_name": "rs0", "read_only": "false"}},
		"no answer":       {nil, map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]string{}
			addMongoTopology(extra, func(command string, hello *mongoHello) bool {
				reply, ok := tc.replies[command]
				*hello = reply
				return ok
			})
			if !maps.Equal(extra, tc.want) {
				t.Fatalf("topology = %v, want %v", extra, tc.want)
			}
		})
	}
}

func TestMongoConnectBuilds(t *testing.T) {
	// Connection is lazy: building a client with credentials and TLS must not error.
	client, err := MongoConnect(Config{
		Host: "127.0.0.1", Port: 27017, User: "u", Password: "p",
		Database: "app", TLS: "skip-verify", Params: map[string]string{"auth_source": "admin"},
	})
	if err != nil {
		t.Fatalf("MongoConnect: %v", err)
	}
	MongoDisconnect(context.Background(), client)
}

func TestMongoProbeUnreachable(t *testing.T) {
	assertProbeRefused(t, mongodbProtocol{}, deadPort(t))
}

// TestMongoClientOptionsConnectDirectly pins that the probe talks to the node it
// was pointed at. Without a direct connection the driver discovers the replica
// set and routes ping and hello to the primary, so a secondary reported
// role=primary and a set without a primary failed a healthy local mongod.
func TestMongoClientOptionsConnectDirectly(t *testing.T) {
	opts := mongoClientOptions(Config{Host: "127.0.0.1", Port: 27017})
	if opts.Direct == nil || !*opts.Direct {
		t.Fatalf("Direct = %v, want true", opts.Direct)
	}
	if len(opts.Hosts) != 1 || opts.Hosts[0] != "127.0.0.1:27017" {
		t.Fatalf("Hosts = %v, want the configured node", opts.Hosts)
	}
}
