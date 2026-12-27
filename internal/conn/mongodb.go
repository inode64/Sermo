package conn

import (
	"context"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"sermo/internal/netutil"
)

// mongoDisconnectTimeout bounds teardown after the operation context expires.
const mongoDisconnectTimeout = 5 * time.Second

const (
	mongoRoleArbiter    = "arbiter"
	mongoRolePrimary    = "primary"
	mongoRoleSecondary  = "secondary"
	mongoRoleStandalone = "standalone"
	mongoRoleUnknown    = "unknown"
	mongoAdminDatabase  = "admin"
	mongoBuildInfoCmd   = "buildInfo"
	mongoHelloCmd       = "hello"
	mongoIsMasterCmd    = "isMaster"
)

// mongodbProtocol probes a MongoDB server.
type mongodbProtocol struct{}

func (mongodbProtocol) Name() string       { return ProtocolNameMongoDB }
func (mongodbProtocol) DefaultPort() int   { return defaultPortMongoDB }
func (mongodbProtocol) RequiresUser() bool { return false }

// Probe pings MongoDB and returns version/topology extras.
func (mongodbProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	client, err := MongoConnect(cfg)
	if err != nil {
		return Result{}, err
	}
	defer func() { MongoDisconnect(ctx, client) }()

	// A direct connection selects the configured node whatever its role, so the
	// ping needs no read preference.
	if err := client.Ping(ctx, nil); err != nil {
		return Result{}, probeErr(ProtocolNameMongoDB, stepPing, err)
	}
	var info struct {
		Version string `bson:"version"`
	}
	// Best effort: a successful ping already proves connect + auth.
	_ = client.Database(mongoAdminDatabase).RunCommand(ctx, bson.D{{Key: mongoBuildInfoCmd, Value: 1}}).Decode(&info)

	extra := map[string]string{}
	addMongoTopology(extra, func(command string, hello *mongoHello) bool {
		return client.Database(mongoAdminDatabase).RunCommand(ctx, bson.D{{Key: command, Value: 1}}).Decode(hello) == nil
	})
	return Result{Version: info.Version, Extra: extra}, nil
}

// mongoHello is what the probe reads from a hello or isMaster reply.
type mongoHello struct {
	IsWritablePrimary bool   `bson:"isWritablePrimary"`
	IsMaster          bool   `bson:"ismaster"`
	Secondary         bool   `bson:"secondary"`
	ArbiterOnly       bool   `bson:"arbiterOnly"`
	SetName           string `bson:"setName"`
	ReadOnly          bool   `bson:"readOnly"`
}

// addMongoTopology runs hello (MongoDB 5.0+) — falling back to the legacy
// isMaster on older servers — and reports the node's replica-set role plus its
// set name and read-only flag. Topology is best effort because the ping already
// proved liveness, but a node that answered neither command has no known role:
// the fields stay out, since the zero reply would read as a standalone.
func addMongoTopology(extra map[string]string, answers func(command string, hello *mongoHello) bool) {
	var hello mongoHello
	if !answers(mongoHelloCmd, &hello) && !answers(mongoIsMasterCmd, &hello) {
		return
	}
	extra[ExtraKeyRole] = mongoRole(hello.IsWritablePrimary || hello.IsMaster, hello.Secondary, hello.ArbiterOnly, hello.SetName)
	extra[ExtraKeyMongoReadOnly] = strconv.FormatBool(hello.ReadOnly)
	putIfSet(extra, ExtraKeyMongoSetName, hello.SetName)
}

// mongoRole classifies a node from its hello/isMaster flags: a member with no
// set name is a standalone; otherwise arbiter/primary/secondary, defaulting to
// "unknown" for a replica-set member in a transient state.
func mongoRole(primary, secondary, arbiter bool, setName string) string {
	switch {
	case setName == "":
		return mongoRoleStandalone
	case arbiter:
		return mongoRoleArbiter
	case primary:
		return mongoRolePrimary
	case secondary:
		return mongoRoleSecondary
	default:
		return mongoRoleUnknown
	}
}

// MongoConnect builds a lazy MongoDB client from cfg.
func MongoConnect(cfg Config) (*mongo.Client, error) {
	client, err := mongo.Connect(mongoClientOptions(cfg))
	if err != nil {
		return nil, probeErr(ProtocolNameMongoDB, stepConnect, err)
	}
	return client, nil
}

// mongoClientOptions connects directly to the configured node. Without it the
// driver discovers a replica set from its seed and routes every operation to
// the primary: a secondary reported role=primary, a set without a primary
// failed a healthy local mongod, and a member advertising another name dropped
// the configured address (and its interface binding) altogether.
func mongoClientOptions(cfg Config) *options.ClientOptions {
	target := newProbeTarget(cfg, defaultPortMongoDB)
	host, _ := target.hostPort()
	opts := options.Client().SetHosts([]string{target.address()}).SetDirect(true)
	if cfg.Interface != "" {
		opts.SetDialer(target.dialer())
	}
	if cfg.User != "" {
		// Auth database: an explicit auth_source, else the target database, else
		// admin (MongoDB's conventional credentials database).
		authSource := cfg.Params[ParamKeyAuthSource]
		if authSource == "" {
			authSource = cfg.Database
		}
		if authSource == "" {
			authSource = mongoAdminDatabase
		}
		opts.SetAuth(options.Credential{Username: cfg.User, Password: cfg.Password, AuthSource: authSource})
	}
	if mode := netutil.NormalizeTLS(cfg.TLS); mode != "" {
		opts.SetTLSConfig(netutil.TLSClientConfigForMode(host, mode))
	}
	return opts
}

// MongoDisconnect closes a MongoDB client with the bounded teardown timeout.
func MongoDisconnect(ctx context.Context, client *mongo.Client) {
	if client == nil {
		return
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mongoDisconnectTimeout)
	defer cancel()
	_ = client.Disconnect(dctx)
}
