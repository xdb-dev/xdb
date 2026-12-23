package drivertest

import (
	"encoding/json"
	"math"
	"time"

	"github.com/xdb-dev/xdb"
)

// articlesSchema is a strict schema with Required, Default, Indexed, and
// Unique fields.
func articlesSchema() xdb.SchemaDef {
	return xdb.Schema("articles",
		xdb.ModeStrict,
		xdb.Description("Articles with defaults and a unique slug"),
		xdb.Field("title", xdb.String, xdb.Required, xdb.Description("Headline")),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Field("views", xdb.Int, xdb.Default(xdb.IntVal(0))),
		xdb.Field("slug", xdb.String, xdb.Unique),
		xdb.Field("body", xdb.String),
	)
}

// kindsSchema declares one optional field of each of the 7 kinds.
func kindsSchema() xdb.SchemaDef {
	return xdb.Schema("kinds",
		xdb.Field("str", xdb.String),
		xdb.Field("num", xdb.Int),
		xdb.Field("real", xdb.Float),
		xdb.Field("flag", xdb.Bool),
		xdb.Field("blob", xdb.Bytes),
		xdb.Field("at", xdb.Time),
		xdb.Field("doc", xdb.JSON),
	)
}

// prefsSchema and configSchema are KV schemas.
func prefsSchema() xdb.SchemaDef {
	return xdb.Schema("prefs", xdb.ModeKV, xdb.Description("Per-user preferences"))
}

func configSchema() xdb.SchemaDef {
	return xdb.Schema("config", xdb.ModeKV)
}

func usersSchema() xdb.SchemaDef {
	return xdb.Schema("users",
		xdb.Field("name", xdb.String, xdb.Required),
		xdb.Field("email", xdb.String, xdb.Unique),
	)
}

func tagsSchema() xdb.SchemaDef {
	return xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
	)
}

// postsSchema declares a required Single edge, a typed Many edge, and a
// polymorphic edge. Define usersSchema and tagsSchema first.
func postsSchema() xdb.SchemaDef {
	return xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String, xdb.Default(xdb.StringVal("draft"))),
		xdb.Edge("author", "users", xdb.Single, xdb.Required, xdb.Description("Writer")),
		xdb.Edge("tags", "tags"),
		xdb.Edge("mentions", "*", xdb.Many),
	)
}

// tasksSchema declares a self edge for multi-hop walks.
func tasksSchema() xdb.SchemaDef {
	return xdb.Schema("tasks",
		xdb.Field("title", xdb.String),
		xdb.Edge("blocks", "tasks"),
	)
}

// notesSchema declares a self edge for transactions and watch.
func notesSchema() xdb.SchemaDef {
	return xdb.Schema("notes",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String),
		xdb.Edge("refs", "notes"),
	)
}

// notesLogSchema shares the "notes" name prefix, so a watch scope that
// matches URIs by plain prefix leaks its events.
func notesLogSchema() xdb.SchemaDef {
	return xdb.Schema("notes_log",
		xdb.Field("title", xdb.String, xdb.Required),
	)
}

// itemsSchema backs the filter, order, and pagination cases.
func itemsSchema() xdb.SchemaDef {
	return xdb.Schema("items",
		xdb.Field("name", xdb.String, xdb.Required),
		xdb.Field("qty", xdb.Int, xdb.Indexed),
		xdb.Field("price", xdb.Float),
		xdb.Field("active", xdb.Bool),
		xdb.Field("tag", xdb.String),
		xdb.Field("created", xdb.Time),
	)
}

// booksSchema backs the typed [xdb.Collection] cases.
func booksSchema() xdb.SchemaDef {
	return xdb.Schema("books",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String),
		xdb.Field("pages", xdb.Int),
		xdb.Field("rating", xdb.Float),
		xdb.Field("available", xdb.Bool),
		xdb.Field("published", xdb.Time),
	)
}

// book is the Go struct bound to booksSchema.
type book struct {
	Title     string    `xdb:"title"`
	Status    string    `xdb:"status"`
	Pages     int       `xdb:"pages"`
	Rating    float64   `xdb:"rating"`
	Available bool      `xdb:"available"`
	Published time.Time `xdb:"published"`
}

// kindCase is one value round trip through a field of kindsSchema.
type kindCase struct {
	name  string
	field string
	value xdb.Value
}

func kindCases() []kindCase {
	ist := time.FixedZone("IST", 5*3600+1800)

	return []kindCase{
		{"string", "str", xdb.StringVal("hello")},
		{"string_empty", "str", xdb.StringVal("")},
		{"string_unicode", "str", xdb.StringVal("日本語 ✓ 'single' \"double\" \\ %_")},
		{"int_zero", "num", xdb.IntVal(0)},
		{"int_negative", "num", xdb.IntVal(-42)},
		{"int_max", "num", xdb.IntVal(math.MaxInt64)},
		{"int_min", "num", xdb.IntVal(math.MinInt64)},
		{"float", "real", xdb.FloatVal(3.14159)},
		{"float_negative", "real", xdb.FloatVal(-0.5)},
		{"float_large", "real", xdb.FloatVal(1e300)},
		{"float_small", "real", xdb.FloatVal(1e-300)},
		{"bool_true", "flag", xdb.BoolVal(true)},
		{"bool_false", "flag", xdb.BoolVal(false)},
		{"bytes", "blob", xdb.BytesVal([]byte{0x00, 0xff, 0x10, 'a', 0x80})},
		{"bytes_empty", "blob", xdb.BytesVal([]byte{})},
		{"time", "at", xdb.TimeVal(time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.UTC))},
		{"time_nanos", "at", xdb.TimeVal(time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC))},
		{"time_zero", "at", xdb.TimeVal(time.Time{})},
		{"time_pre_1970", "at", xdb.TimeVal(time.Date(1969, 7, 20, 20, 17, 40, 500000000, time.UTC))},
		{"time_year_1066", "at", xdb.TimeVal(time.Date(1066, 10, 14, 9, 0, 0, 0, time.UTC))},
		{"time_year_9999", "at", xdb.TimeVal(time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC))},
		{"time_non_utc", "at", xdb.TimeVal(time.Date(2024, 1, 2, 3, 4, 5, 0, ist))},
		{"json_object", "doc", xdb.JSONVal(json.RawMessage(`{"a":1,"b":[true,null,"x"],"c":{"d":1.5}}`))},
		{"json_array", "doc", xdb.JSONVal(json.RawMessage(`[1,2,3]`))},
		{"json_string", "doc", xdb.JSONVal(json.RawMessage(`"text"`))},
	}
}
