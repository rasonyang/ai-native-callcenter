// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
)

// The server implements the generated contract interface: an operation added
// to docs/openapi.json fails this build until the server grows its method.
// This is the compile-time half of spec-first; `make api-check` is the other.
//
// Each operation is implemented under its contract name in the file that owns
// its subject — extensions and queues in catalog_handlers.go, CDRs and reports
// in ledger_handlers.go, and so on. There are no adapters in between.
var _ api.ServerInterface = (*Server)(nil)

// apiWrapper mounts contract operations on the route table with the generated
// parameter binding in front, so path, query and header parameters arrive
// parsed and validated and no handler reads a raw parameter.
func (s *Server) apiWrapper() *api.ServerInterfaceWrapper {
	return &api.ServerInterfaceWrapper{
		Handler:          s,
		ErrorHandlerFunc: writeParamError,
		// The contract's own authorization, applied to every operation
		// mounted through the wrapper. It sits here rather than beside each
		// route because it reads the route: this is the first moment chi has
		// resolved which operation was matched, which is what lets the
		// generated table answer instead of a hand-placed guard.
		//
		// Middlewares wrap in order, so the last is outermost: authorization
		// answers first, then enforceQueryParams holds each query value the
		// binding accepted to what the contract allows.
		HandlerMiddlewares: []api.MiddlewareFunc{s.enforceQueryParams, s.enforceContract},
	}
}

// writeParamError translates generated binding failures into the standard
// envelope: 400 VALIDATION_FAILED naming the parameter that was rejected, with
// a message that says what was wrong with it, one per kind of failure.
func writeParamError(w http.ResponseWriter, r *http.Request, err error) {
	field, message := "", "a parameter cannot be read"
	var invalidFormat *api.InvalidParamFormatError
	var requiredParam *api.RequiredParamError
	var requiredHeader *api.RequiredHeaderError
	var unmarshaling *api.UnmarshalingParamError
	var tooMany *api.TooManyValuesForParamError
	switch {
	case errors.As(err, &invalidFormat):
		field, message = invalidFormat.ParamName, invalidFormat.ParamName+" cannot be read as its declared type"
		// The binding refuses a repeated single-value query parameter with
		// the same error as an unreadable one; the request tells them apart.
		if n := len(r.URL.Query()[field]); n > 1 {
			message = fmt.Sprintf("%s takes one value, got %d", field, n)
		}
	case errors.As(err, &requiredParam):
		field, message = requiredParam.ParamName, requiredParam.ParamName+" is required"
	case errors.As(err, &requiredHeader):
		field, message = requiredHeader.ParamName, "the "+requiredHeader.ParamName+" header is required"
	case errors.As(err, &unmarshaling):
		field, message = unmarshaling.ParamName, unmarshaling.ParamName+" cannot be read as JSON"
	case errors.As(err, &tooMany):
		field, message = tooMany.ParamName, fmt.Sprintf("%s takes one value, got %d", tooMany.ParamName, tooMany.Count)
	}
	var params map[string]any
	if field != "" {
		params = map[string]any{"field": field}
	}
	writeError(w, http.StatusBadRequest, CodeValidationFailed, message, params)
}
