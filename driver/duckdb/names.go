package duckdb

import "strings"

// keywords holds the DuckDB keywords that need quotes as a name in some
// position: every category of duckdb_keywords() except unreserved.
var keywords = map[string]bool{}

func init() {
	words := "all analyze and anti any array as asc asof asymmetric at authorization between bigint " +
		"binary bit boolean both by case cast char character check coalesce collate collation column columns " +
		"concurrently constraint create cross dec decimal default deferrable desc describe distinct do else " +
		"end except exists extract false fetch float for foreign freeze from full generated glob group " +
		"grouping grouping_id having ilike in initially inner inout int integer intersect interval into is " +
		"isnull join lambda lateral leading left like limit map national natural nchar none not notnull null " +
		"nullif numeric offset on only or order out outer overlaps overlay pivot pivot_longer pivot_wider " +
		"placing position positional precision primary qualify real references returning right row select " +
		"semi setof show similar smallint some struct substring summarize symmetric table tablesample then " +
		"time timestamp to trailing treat trim true try_cast tuple union unique unpack unpivot using values " +
		"varchar variadic verbose when where window with xmlattributes xmlconcat xmlelement xmlexists " +
		"xmlforest xmlnamespaces xmlparse xmlpi xmlroot xmlserialize xmltable"
	for _, w := range strings.Fields(words) {
		keywords[w] = true
	}
	keywords["analyse"] = true //nolint:misspell // DuckDB accepts both spellings.
}

// quoteNames quotes the names of query that are DuckDB keywords, such as a
// field named "at". [sqlstore.Store] writes schema and field names, which
// are lowercase, without quotes, and writes SQL keywords in uppercase. So a
// lowercase keyword is a name. Do not use it on SQL from a caller.
func quoteNames(query string) string {
	var out strings.Builder
	for i := 0; i < len(query); {
		c := query[i]
		end := i + 1
		switch {
		case c == '\'' || c == '"':
			// A doubled quote inside reads as two adjacent quoted parts.
			for end < len(query) && query[end] != c {
				end++
			}
			end = min(end+1, len(query))
		case isWordByte(c):
			for end < len(query) && isWordByte(query[end]) {
				end++
			}
		}

		token := query[i:end]
		if keywords[token] {
			token = `"` + token + `"`
		}
		out.WriteString(token)
		i = end
	}
	return out.String()
}

func isWordByte(c byte) bool {
	isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	isDigit := c >= '0' && c <= '9'
	return isLetter || isDigit || c == '_' || c == '$'
}
