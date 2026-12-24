package sqlite

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// RegisterFunc registers a Go function as a SQLite scalar function for this
// connection only.
//
// Mattn-compatibility API: the function impl may have any signature whose
// argument and return types are supported. Supported argument types are
// int*, uint*, float64, bool, string, []byte, time.Time, and any (which
// receives the value as the corresponding Go type from the SQLite value).
// The function may return a single value, or (value, error). The last
// argument may be variadic. A time.Time result is stored as an integer,
// as modernc.org/sqlite stores it: Unix seconds, or the connection's
// _time_integer_format unit when one is set.
//
// Setting pure=true marks the function as deterministic (SQLITE_DETERMINISTIC),
// allowing SQLite to use it inside indexes and to fold its result for repeated
// invocations with identical arguments.
//
// The function is registered on this connection only, mirroring mattn's
// per-connection registration model.
func (c *Conn) RegisterFunc(name string, impl any, pure bool) error {
	scalar, nArg, err := reflectScalar(impl)
	if err != nil {
		return fmt.Errorf("RegisterFunc %q: %w", name, err)
	}
	return c.registerScalarFunction(name, nArg, pure, scalar)
}

// RegisterAggregator registers a Go type with Step and Done methods as a SQLite
// aggregate function for this connection only.
//
// Mattn-compatibility API: the impl argument must be a function that returns a
// new instance of an aggregate type — a concrete type or an interface — and
// optionally an error, which fails the query. Each invocation of the aggregate
// at SQL query time creates one instance via impl(), then calls its Step(...)
// for each row and its Done() at the end. Step's argument types follow the
// same rules as RegisterFunc; it returns nothing or an error, which fails the
// query. Done returns the aggregate value, optionally with an error.
//
// The aggregate also works as a window function (with an OVER clause) whose
// frame starts at UNBOUNDED PRECEDING, the default frame included, and in any
// frame of an OVER clause with an EXCLUDE clause, which SQLite evaluates by
// stepping each frame afresh. Any other frame whose start moves (ROWS BETWEEN
// 1 PRECEDING AND CURRENT ROW, say) needs a row's contribution removed, which
// Step and Done cannot express, so such a query fails; use
// [Conn.RegisterWindowFunction] for those.
//
// Setting pure=true marks the aggregate as deterministic.
func (c *Conn) RegisterAggregator(name string, impl any, pure bool) error {
	factory, nArg, err := reflectAggregator(impl)
	if err != nil {
		return fmt.Errorf("RegisterAggregator %q: %w", name, err)
	}
	return c.registerAggregateFunction(name, nArg, pure, factory)
}

// RegisterCollation registers a Go comparator as a named SQLite collation for
// this connection only. The comparator must obey the standard sort contract:
// negative if a < b, zero if a == b, positive if a > b. A panic in cmp is
// recovered, as described on [RegisterCollationUtf8]: the two strings compare
// equal, and an index that uses the collation can be left out of order until
// REINDEX.
//
// Mattn-compatibility API equivalent to SQLiteConn.RegisterCollation.
func (c *Conn) RegisterCollation(name string, cmp func(a, b string) int) error {
	return c.withCName(name, func(cName uintptr) error {
		xCollations.mu.Lock()
		id := xCollations.ids.next()
		xCollations.m[id] = cmp
		xCollations.mu.Unlock()

		coll := &collation{
			zName: cName,
			pApp:  id,
			enc:   sqlite3.SQLITE_UTF8,
		}
		if err := c.createCollationInternal(coll); err != nil {
			xCollations.mu.Lock()
			delete(xCollations.m, id)
			xCollations.ids.reclaim(id)
			xCollations.mu.Unlock()
			return err
		}
		c.collIDs = append(c.collIDs, id)
		return nil
	})
}

// cNameFreed, set by a test, is called each time withCName frees a name.
var cNameFreed func()

// withCName calls register with a C copy of name, which it frees when
// register returns: SQLite copies the name of a function or collation it
// creates, so the copy is needed only for the call.
func (c *conn) withCName(name string, register func(cName uintptr) error) error {
	if c.closed() {
		return errConnClosed
	}
	cName, err := libc.CString(name)
	if err != nil {
		return err
	}
	defer func() {
		libc.Xfree(c.tls, cName)
		if cNameFreed != nil {
			cNameFreed()
		}
	}()
	return register(cName)
}

func (c *conn) registerScalarFunction(name string, nArg int32, pure bool, fn func(*FunctionContext, []driver.Value) (driver.Value, error)) error {
	return c.withCName(name, func(cName uintptr) error {
		return c.registerScalarFunctionNamed(cName, nArg, pure, fn)
	})
}

func (c *conn) registerScalarFunctionNamed(cName uintptr, nArg int32, pure bool, fn func(*FunctionContext, []driver.Value) (driver.Value, error)) error {
	enc := int32(sqlite3.SQLITE_UTF8)
	if pure {
		enc |= sqlite3.SQLITE_DETERMINISTIC
	}
	xFuncs.mu.Lock()
	id := xFuncs.ids.next()
	xFuncs.m[id] = xFuncEntry{fn: fn} // reflective args are converted; always copied
	xFuncs.mu.Unlock()

	udf := &userDefinedFunction{
		zFuncName: cName,
		nArg:      nArg,
		eTextRep:  enc,
		scalar:    true,
		pApp:      id,
	}
	if err := c.createFunctionInternal(udf); err != nil {
		xFuncs.mu.Lock()
		delete(xFuncs.m, id)
		xFuncs.ids.reclaim(id)
		xFuncs.mu.Unlock()
		return err
	}
	c.fnIDs = append(c.fnIDs, id)
	return nil
}

// registerAggregateFunction registers factory's aggregate as name, with an
// inverse (xValue and xInverse): SQLite accepts an aggregate in an OVER clause
// only then, and it moves a sliding frame by calling WindowInverse.
func (c *conn) registerAggregateFunction(name string, nArg int32, pure bool, factory func(FunctionContext) (AggregateFunction, error)) error {
	return c.withCName(name, func(cName uintptr) error {
		return c.registerAggregateFunctionNamed(cName, nArg, pure, factory)
	})
}

func (c *conn) registerAggregateFunctionNamed(cName uintptr, nArg int32, pure bool, factory func(FunctionContext) (AggregateFunction, error)) error {
	enc := int32(sqlite3.SQLITE_UTF8)
	if pure {
		enc |= sqlite3.SQLITE_DETERMINISTIC
	}
	xAggregateFactories.mu.Lock()
	id := xAggregateFactories.ids.next()
	xAggregateFactories.m[id] = xAggregateFactoryEntry{factory: factory}
	xAggregateFactories.mu.Unlock()

	udf := &userDefinedFunction{
		zFuncName: cName,
		nArg:      nArg,
		eTextRep:  enc,
		scalar:    false,
		pApp:      id,
	}
	if err := c.createFunctionInternal(udf); err != nil {
		xAggregateFactories.mu.Lock()
		delete(xAggregateFactories.m, id)
		xAggregateFactories.ids.reclaim(id)
		xAggregateFactories.mu.Unlock()
		return err
	}
	c.aggIDs = append(c.aggIDs, id)
	return nil
}

// reflectScalar wraps a user function so it can be called from SQLite. It
// returns a driver.Value-shaped scalar function and the matching argument
// count for sqlite3_create_function (negative for variadic).
func reflectScalar(impl any) (func(*FunctionContext, []driver.Value) (driver.Value, error), int32, error) {
	v := reflect.ValueOf(impl)
	t := v.Type()
	if t.Kind() != reflect.Func {
		return nil, 0, fmt.Errorf("impl must be a function, got %T", impl)
	}

	nin := t.NumIn()
	variadic := t.IsVariadic()
	nArg := int32(nin)
	if variadic {
		nArg = -1
	}

	// Pre-validate argument types and pre-build converters.
	converters := make([]func(driver.Value) (reflect.Value, error), nin)
	for i := range nin {
		argT := t.In(i)
		if variadic && i == nin-1 {
			argT = argT.Elem()
		}
		conv, err := valueConverter(argT)
		if err != nil {
			return nil, 0, fmt.Errorf("arg %d: %w", i, err)
		}
		converters[i] = conv
	}

	// Validate return signature: must be (T) or (T, error).
	nout := t.NumOut()
	if nout < 1 || nout > 2 {
		return nil, 0, fmt.Errorf("impl must return (value) or (value, error), has %d returns", nout)
	}
	if nout == 2 && !t.Out(1).Implements(errType) {
		return nil, 0, fmt.Errorf("impl second return must be error, got %v", t.Out(1))
	}

	// Pool per-UDF-registration. The closure runs per row of every
	// query using this UDF, and the reflect.Value slice it allocates
	// dominates the per-row cost for trivial UDFs. Pool keyed by the
	// fixed `nin` lets us reuse the buffer across calls; variadic
	// UDFs grow past nin and discard rather than shrink-and-put.
	argsPool := sync.Pool{
		New: func() any {
			s := make([]reflect.Value, nin)
			return &s
		},
	}

	scalar := func(ctx *FunctionContext, args []driver.Value) (driver.Value, error) {
		var callArgs []reflect.Value
		var pooled *[]reflect.Value
		// Defer the pool return so a user-UDF panic propagating out of
		// v.Call still recycles the buffer. The previous form returned
		// only on the success/early-error paths and dropped the buffer
		// on panic.
		defer func() {
			if pooled != nil {
				argsPool.Put(pooled)
			}
		}()
		if variadic {
			fixed := nin - 1
			if len(args) < fixed {
				return nil, fmt.Errorf("expected at least %d args, got %d", fixed, len(args))
			}
			callArgs = make([]reflect.Value, fixed, len(args))
			for i := range fixed {
				rv, err := converters[i](args[i])
				if err != nil {
					return nil, fmt.Errorf("arg %d: %w", i, err)
				}
				callArgs[i] = rv
			}
			varConv := converters[nin-1]
			for i := fixed; i < len(args); i++ {
				rv, err := varConv(args[i])
				if err != nil {
					return nil, fmt.Errorf("arg %d: %w", i, err)
				}
				callArgs = append(callArgs, rv)
			}
		} else {
			if len(args) != nin {
				return nil, fmt.Errorf("expected %d args, got %d", nin, len(args))
			}
			pooled = argsPool.Get().(*[]reflect.Value)
			callArgs = (*pooled)[:nin]
			for i := range nin {
				rv, err := converters[i](args[i])
				if err != nil {
					return nil, fmt.Errorf("arg %d: %w", i, err)
				}
				callArgs[i] = rv
			}
		}
		out := v.Call(callArgs)
		if nout == 2 {
			if err := resultErr(out[1]); err != nil {
				return nil, err
			}
		}
		return goToDriverValue(out[0]), nil
	}

	return scalar, nArg, nil
}

// reflectAggregator validates that impl is `func() X` or `func() (X, error)`
// where X — a concrete type or an interface — has a Step and a Done method.
// It returns an AggregateFunction factory that wraps each instance.
func reflectAggregator(impl any) (func(FunctionContext) (AggregateFunction, error), int32, error) {
	v := reflect.ValueOf(impl)
	if !v.IsValid() || v.Kind() != reflect.Func || v.IsNil() {
		return nil, 0, fmt.Errorf("impl must be a function returning the aggregate state, got %T", impl)
	}
	t := v.Type()
	if t.NumIn() != 0 || t.NumOut() < 1 || t.NumOut() > 2 || (t.NumOut() == 2 && !t.Out(1).Implements(errType)) {
		return nil, 0, fmt.Errorf("aggregate factory must be func() State or func() (State, error)")
	}
	stateT := t.Out(0)
	stepM, ok := stateT.MethodByName("Step")
	if !ok {
		return nil, 0, fmt.Errorf("aggregate state type %v has no Step method", stateT)
	}
	doneM, ok := stateT.MethodByName("Done")
	if !ok {
		return nil, 0, fmt.Errorf("aggregate state type %v has no Done method", stateT)
	}
	// A method of a concrete type has the receiver as its first In; one of
	// an interface has none.
	recv := 1
	if stateT.Kind() == reflect.Interface {
		recv = 0
	}

	stepT := stepM.Type
	stepIn := stepT.NumIn() - recv
	stepVariadic := stepT.IsVariadic()
	nArg := int32(stepIn)
	if stepVariadic {
		nArg = -1
	}
	stepConv := make([]func(driver.Value) (reflect.Value, error), stepIn)
	for i := range stepIn {
		argT := stepT.In(i + recv)
		if stepVariadic && i == stepIn-1 {
			argT = argT.Elem()
		}
		conv, err := valueConverter(argT)
		if err != nil {
			return nil, 0, fmt.Errorf("Step arg %d: %w", i, err)
		}
		stepConv[i] = conv
	}
	// Step returns nothing or an error, as with mattn/go-sqlite3.
	stepOut := stepT.NumOut()
	if stepOut > 1 || (stepOut == 1 && !stepT.Out(0).Implements(errType)) {
		return nil, 0, fmt.Errorf("aggregate Step must return nothing or error")
	}

	// Done: must return (T) or (T, error).
	doneT := doneM.Type
	if doneT.NumIn() != recv {
		return nil, 0, fmt.Errorf("aggregate Done method must take no arguments")
	}
	doneOut := doneT.NumOut()
	if doneOut < 1 || doneOut > 2 {
		return nil, 0, fmt.Errorf("aggregate Done must return (value) or (value, error)")
	}
	if doneOut == 2 && !doneT.Out(1).Implements(errType) {
		return nil, 0, fmt.Errorf("aggregate Done second return must be error")
	}

	factory := func(_ FunctionContext) (AggregateFunction, error) {
		out := v.Call(nil)
		if len(out) == 2 {
			if err := resultErr(out[1]); err != nil {
				return nil, err
			}
		}
		state := out[0]
		if (state.Kind() == reflect.Interface || state.Kind() == reflect.Pointer) && state.IsNil() {
			return nil, fmt.Errorf("aggregate factory returned a nil %v", stateT)
		}
		return &reflectAggregate{
			stepFn:       state.Method(stepM.Index),
			doneFn:       state.Method(doneM.Index),
			stepConv:     stepConv,
			stepVariadic: stepVariadic,
			stepFixed:    stepIn,
			stepErr:      stepOut == 1,
			doneOut:      doneOut,
		}, nil
	}
	return factory, nArg, nil
}

// reflectAggregate is an instance of a RegisterAggregator aggregate.
type reflectAggregate struct {
	stepFn       reflect.Value // the state's Step, bound to it
	doneFn       reflect.Value // the state's Done, bound to it
	stepConv     []func(driver.Value) (reflect.Value, error)
	stepVariadic bool
	stepFixed    int
	stepErr      bool // Step returns an error
	doneOut      int
}

func (r *reflectAggregate) Step(ctx *FunctionContext, rowArgs []driver.Value) error {
	args := make([]reflect.Value, 0, len(rowArgs))
	if r.stepVariadic {
		fixed := r.stepFixed - 1
		if len(rowArgs) < fixed {
			return fmt.Errorf("expected at least %d Step args, got %d", fixed, len(rowArgs))
		}
		for i := range fixed {
			rv, err := r.stepConv[i](rowArgs[i])
			if err != nil {
				return fmt.Errorf("Step arg %d: %w", i, err)
			}
			args = append(args, rv)
		}
		varConv := r.stepConv[r.stepFixed-1]
		for i := fixed; i < len(rowArgs); i++ {
			rv, err := varConv(rowArgs[i])
			if err != nil {
				return fmt.Errorf("Step arg %d: %w", i, err)
			}
			args = append(args, rv)
		}
	} else {
		if len(rowArgs) != r.stepFixed {
			return fmt.Errorf("expected %d Step args, got %d", r.stepFixed, len(rowArgs))
		}
		for i, a := range rowArgs {
			rv, err := r.stepConv[i](a)
			if err != nil {
				return fmt.Errorf("Step arg %d: %w", i, err)
			}
			args = append(args, rv)
		}
	}
	out := r.stepFn.Call(args)
	if r.stepErr {
		return resultErr(out[0])
	}
	return nil
}

// WindowInverse fails: a Step/Done aggregate cannot remove a row. SQLite calls
// it only when a window frame's start moves (and the OVER clause has no
// EXCLUDE clause), and an aggregate registered without an inverse could not
// be used in an OVER clause at all.
func (r *reflectAggregate) WindowInverse(ctx *FunctionContext, rowArgs []driver.Value) error {
	return errors.New("sqlite: a RegisterAggregator aggregate cannot remove a row, so it supports only window frames that start at UNBOUNDED PRECEDING; use RegisterWindowFunction for a sliding frame")
}

func (r *reflectAggregate) WindowValue(ctx *FunctionContext) (driver.Value, error) {
	out := r.doneFn.Call(nil)
	if r.doneOut == 2 {
		if err := resultErr(out[1]); err != nil {
			return nil, err
		}
	}
	return goToDriverValue(out[0]), nil
}

func (r *reflectAggregate) Final(ctx *FunctionContext) {
	// No-op: WindowValue is responsible for returning the result. SQLite calls
	// Final after WindowValue to release per-aggregate resources; reflective
	// aggregates have nothing to release.
}

// resultErr returns v, a result of a type that implements error, as an error:
// nil only for a nil value of a nillable result type (a nil error, or a nil
// *E declared as *E); a struct or string error type is always an error.
func resultErr(v reflect.Value) error {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if v.IsNil() {
			return nil
		}
	}
	return v.Interface().(error)
}
