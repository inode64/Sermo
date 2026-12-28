package config

import "testing"

func TestValidateMongoDBQueryCheck(t *testing.T) {
	assertServiceValidation(t, `
name: mongo
service: x
checks:
  jobs: { type: mongodb-query, database: app, collection: jobs, filter: '{"_id":{"$oid":"65f0c0ffee65f0c0ffee65f0"}}', op: "<", value: "100" }
`, "checks.jobs", `
name: mongo
service: x
checks:
  numeric: { type: mongodb-query, database: app, collection: jobs, op: "<", value: many }
  regex: { type: mongodb-query, database: app, collection: jobs, op: "=~", value: "[" }
  oid: { type: mongodb-query, database: app, collection: jobs, filter: '{"_id":{"$oid":"xyz"}}', op: "<", value: 1 }
  date: { type: mongodb-query, database: app, collection: jobs, pipeline: '[{"$match":{"at":{"$date":"yesterday"}}}]', result: n, op: "<", value: 1 }
  trailing: { type: mongodb-query, command: '{"ping":1} {"ping":2}', result: ok, op: "==", value: 1 }
  both: { type: mongodb-query, database: app, collection: jobs, filter: '{"a":1}', pipeline: '[{"$count":"n"}]', result: n, op: "<", value: 1 }
  filtered: { type: mongodb-query, command: '{"count":"jobs"}', filter: '{"a":1}', result: n, op: "<", value: 1 }
`,
		`checks.numeric value "many" must be numeric for op <`,
		"checks.regex value is not a valid regexp",
		"checks.oid.filter: parse mongodb document",
		"checks.date.pipeline: parse mongodb pipeline",
		"checks.trailing.command must be a JSON object",
		"checks.both: filter cannot be combined with pipeline",
		"checks.filtered: command cannot be combined with collection/filter/pipeline")
}
