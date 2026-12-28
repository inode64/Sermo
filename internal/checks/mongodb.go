package checks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
)

// mongoCheck compares a scalar MongoDB query result. OK means op/value matched.
// Supported shapes:
//   - count:     a `collection` (+ optional JSON `filter`) — compares the
//     matching document count.
//   - aggregate: a `collection` + JSON `pipeline` — runs the pipeline and pulls
//     the scalar at the dotted `result` path from the first document.
//   - command:   a JSON `command` run on the database — pulls the scalar at the
//     dotted `result` path from the reply.
//
// Use a read-only user; the query is run as given.
type mongoCheck struct {
	base
	cfg        conn.Config
	mode       string // count | aggregate | command
	database   string
	collection string
	filter     any
	pipeline   any
	command    any
	resultPath []string // dotted result path (aggregate/command)
	valueMatcher
}

const (
	mongoModeCount     = "count"
	mongoModeAggregate = "aggregate"
	mongoModeCommand   = "command"
)

func (c mongoCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	client, err := conn.MongoConnect(c.cfg)
	if err != nil {
		return c.unavailableResult("mongodb: "+err.Error(), start)
	}
	defer func() { conn.MongoDisconnect(ctx, client) }()

	result, err := c.scalar(ctx, client)
	if err != nil {
		return c.unavailableResult("mongodb: "+err.Error(), start)
	}

	return finishScalarCompare(c.base, "mongodb", result, c.valueMatcher, start, map[string]any{
		DataKeyMode: c.mode,
	})
}

// scalar runs the configured query and returns the scalar to compare.
func (c mongoCheck) scalar(ctx context.Context, client *mongo.Client) (string, error) {
	db := client.Database(c.database)
	switch c.mode {
	case mongoModeCount:
		n, err := db.Collection(c.collection).CountDocuments(ctx, c.filter)
		if err != nil {
			return "", fmt.Errorf("mongodb count: %w", err)
		}
		return strconv.FormatInt(n, numericBaseDecimal), nil
	case mongoModeAggregate:
		cur, err := db.Collection(c.collection).Aggregate(ctx, c.pipeline)
		if err != nil {
			return "", fmt.Errorf("mongodb aggregate: %w", err)
		}
		defer func() { _ = cur.Close(ctx) }()
		if !cur.Next(ctx) {
			if err := cur.Err(); err != nil {
				return "", fmt.Errorf("mongodb aggregate: %w", err)
			}
			return "", errors.New("aggregation returned no documents")
		}
		return mongoLookup(cur.Current, c.resultPath)
	default: // mongoModeCommand
		raw, err := db.RunCommand(ctx, c.command).Raw()
		if err != nil {
			return "", fmt.Errorf("mongodb command: %w", err)
		}
		return mongoLookup(raw, c.resultPath)
	}
}

// mongoLookup pulls the scalar at a dotted path from a BSON document.
func mongoLookup(raw bson.Raw, path []string) (string, error) {
	rv, err := raw.LookupErr(path...)
	if err != nil {
		return "", fmt.Errorf("result path %q not found", strings.Join(path, "."))
	}
	s, ok := mongoRawScalar(rv)
	if !ok {
		return "", fmt.Errorf("result path %q is not a scalar value", strings.Join(path, "."))
	}
	return s, nil
}

// mongoRawScalar renders a scalar BSON value (string/number/bool) as a string for
// comparison. Non-scalar values (documents, arrays, dates) report false.
func mongoRawScalar(rv bson.RawValue) (string, bool) {
	switch rv.Type {
	case bson.TypeString:
		return rv.StringValue(), true
	case bson.TypeInt32:
		return strconv.FormatInt(int64(rv.Int32()), numericBaseDecimal), true
	case bson.TypeInt64:
		return strconv.FormatInt(rv.Int64(), numericBaseDecimal), true
	case bson.TypeDouble:
		return strconv.FormatFloat(rv.Double(), floatFormatFixed, floatPrecisionAuto, numericBits64), true
	case bson.TypeDecimal128:
		return rv.Decimal128().String(), true
	case bson.TypeBoolean:
		return strconv.FormatBool(rv.Boolean()), true
	default:
		return "", false
	}
}

// buildMongoCheck builds a mongodb-query check.
func buildMongoCheck(b base, entry map[string]any) (Check, string) {
	op, value, msg := assertOpValue(entry, CheckTypeMongoDBQuery)
	if msg != "" {
		return nil, msg
	}

	c := mongoCheck{base: b, cfg: mongoConnConfig(entry), database: cfgval.AsString(entry[CheckKeyDatabase]), collection: cfgval.AsString(entry[CheckKeyCollection]), valueMatcher: newValueMatcher(op, value)}
	pipeline := cfgval.AsString(entry[CheckKeyPipeline])
	switch {
	case cfgval.AsString(entry[CheckKeyCommand]) != "":
		c, msg = c.withCommand(entry)
	case c.collection == "":
		return nil, "mongodb-query check requires a collection (+filter), a collection+pipeline, or a command"
	case c.database == "":
		return nil, "mongodb-query check: a collection query requires a database"
	case pipeline != "":
		c, msg = c.withPipeline(entry, pipeline)
	default:
		c, msg = c.withCount(entry)
	}
	if msg != "" {
		return nil, "mongodb-query check: " + msg
	}
	return c, ""
}

// withCommand returns c set to run the database command of entry. Like its
// siblings, it also returns why the entry cannot be used, or "".
func (c mongoCheck) withCommand(entry map[string]any) (mongoCheck, string) {
	resultPath := cfgval.AsString(entry[CheckKeyResult])
	if c.collection != "" || cfgval.AsString(entry[CheckKeyFilter]) != "" || cfgval.AsString(entry[CheckKeyPipeline]) != "" {
		return c, "command cannot be combined with collection/filter/pipeline"
	}
	if resultPath == "" {
		return c, "command requires a result path"
	}
	doc, err := parseMongoDoc(cfgval.AsString(entry[CheckKeyCommand]))
	if err != nil {
		return c, "invalid command JSON: " + err.Error()
	}
	if c.database == "" {
		c.database = "admin"
	}
	c.mode, c.command, c.resultPath = mongoModeCommand, doc, strings.Split(resultPath, ".")
	return c, ""
}

func (c mongoCheck) withPipeline(entry map[string]any, text string) (mongoCheck, string) {
	resultPath := cfgval.AsString(entry[CheckKeyResult])
	if cfgval.AsString(entry[CheckKeyFilter]) != "" {
		return c, "filter cannot be combined with pipeline; use a $match stage"
	}
	if resultPath == "" {
		return c, "pipeline requires a result path"
	}
	pipeline, err := parseMongoPipeline(text)
	if err != nil {
		return c, "invalid pipeline JSON: " + err.Error()
	}
	c.mode, c.pipeline, c.resultPath = mongoModeAggregate, pipeline, strings.Split(resultPath, ".")
	return c, ""
}

func (c mongoCheck) withCount(entry map[string]any) (mongoCheck, string) {
	filter := bson.D{}
	if text := cfgval.AsString(entry[CheckKeyFilter]); text != "" {
		doc, err := parseMongoDoc(text)
		if err != nil {
			return c, "invalid filter JSON: " + err.Error()
		}
		filter = doc
	}
	c.mode, c.filter = mongoModeCount, filter
	return c, ""
}

// mongoConnConfig builds a conn.Config for a mongodb-query check, defaulting the
// port to MongoDB's standard port (via the conn registry) and carrying an
// optional auth_source.
func mongoConnConfig(entry map[string]any) conn.Config {
	cfg := databaseConnectionConfig(entry)
	if as := cfgval.AsString(entry[CheckKeyAuthSource]); as != "" {
		cfg.Params = map[string]string{conn.ParamKeyAuthSource: as}
	}
	return preparedConnectionConfig(conn.ProtocolNameMongoDB, cfg, entry)
}

// ValidateMongoDocument reports why the driver cannot read s, a filter or a
// command, as an extended JSON document.
func ValidateMongoDocument(s string) error {
	_, err := parseMongoDoc(s)
	return err
}

// ValidateMongoPipeline reports why the driver cannot read s as an extended
// JSON aggregation pipeline.
func ValidateMongoPipeline(s string) error {
	_, err := parseMongoPipeline(s)
	return err
}

// parseMongoDoc parses an (extended) JSON object into a BSON document.
func parseMongoDoc(s string) (bson.D, error) {
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(s), false, &d); err != nil {
		return nil, fmt.Errorf("parse mongodb document: %w", err)
	}
	return d, nil
}

// parseMongoPipeline parses an (extended) JSON array into an aggregation pipeline.
// ExtJSON requires a document at the top level, so the array is wrapped and the
// value extracted.
func parseMongoPipeline(s string) (any, error) {
	if !strings.HasPrefix(strings.TrimSpace(s), "[") {
		return nil, errors.New("pipeline must be a JSON array")
	}
	var wrap struct {
		Pipeline any `bson:"p"`
	}
	if err := bson.UnmarshalExtJSON([]byte(`{"p":`+s+`}`), false, &wrap); err != nil {
		return nil, fmt.Errorf("parse mongodb pipeline: %w", err)
	}
	return wrap.Pipeline, nil
}
