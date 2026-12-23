package sqlstore

import (
	"fmt"

	"github.com/xdb-dev/xdb"
)

func newError(code xdb.ErrorCode, sentinel error, uri, format string, args ...any) *xdb.Error {
	return &xdb.Error{
		Code:    code,
		Message: fmt.Sprintf(format, args...),
		URI:     uri,
		Err:     sentinel,
	}
}

func invalidArgument(uri, format string, args ...any) error {
	return newError(xdb.CodeInvalidArgument, xdb.ErrInvalidArgument, uri, format, args...)
}

func notFound(uri, format string, args ...any) error {
	return newError(xdb.CodeNotFound, xdb.ErrNotFound, uri, format, args...)
}

func conflict(uri string, want int64) error {
	return newError(xdb.CodeConflict, xdb.ErrConflict, uri, "stored version does not match %d", want)
}

func schemaViolation(uri, format string, args ...any) error {
	return newError(xdb.CodeSchemaViolation, xdb.ErrSchemaViolation, uri, format, args...)
}

func crossNamespace(txNS, ns string) error {
	return newError(
		xdb.CodeCrossNamespaceTx,
		xdb.ErrCrossNamespaceTx,
		"",
		"transaction on namespace %q cannot touch namespace %q",
		txNS,
		ns,
	)
}

// classify maps a SQL error through [Dialect.ClassifyError]. It returns nil
// for a nil err.
func (s *Store) classify(err error) error {
	if err == nil {
		return nil
	}
	return s.dialect.ClassifyError(err)
}
