// Package strict makes a reflective SQL scalar return NULL when any of its
// arguments is NULL, without running it: PostgreSQL's STRICT, and the
// convention SQLite's own scalars follow. (*sqlite.Conn).RegisterFunc
// turns a NULL into the zero value of a typed parameter, so md5(NULL)
// would hash the empty string and levenshtein(NULL, 'abc') return 3.
package strict

import (
	"database/sql/driver"
	"fmt"
	"reflect"
)

var (
	anyType   = reflect.TypeFor[any]()
	errorType = reflect.TypeFor[error]()
)

// Func returns fn wrapped for (*sqlite.Conn).RegisterFunc so that a NULL
// in any argument, variadic ones included, returns NULL without calling
// fn. fn's parameters must be any (or driver.Value), string, []byte,
// bool, an integer or a float type (the last may be variadic), converted from the SQL value as
// RegisterFunc converts them; it returns one value, optionally followed
// by an error. The wrapper keeps fn's arity, so SQLite still rejects a
// call with the wrong number of arguments.
//
// Func panics if fn has any other shape: it runs while an extension
// registers, where a wrong signature is a programming error.
func Func(fn any) any {
	v := reflect.ValueOf(fn)
	t := v.Type()
	if t.Kind() != reflect.Func {
		panic(fmt.Sprintf("strict.Func: %T is not a function", fn))
	}
	if n := t.NumOut(); n < 1 || n > 2 || (n == 2 && t.Out(1) != errorType) {
		panic(fmt.Sprintf("strict.Func: %v must return (T) or (T, error)", t))
	}
	variadic := t.IsVariadic()
	in := make([]reflect.Type, t.NumIn())
	convs := make([]converter, t.NumIn())
	for i := range in {
		pt := t.In(i)
		in[i] = anyType
		if variadic && i == len(in)-1 {
			pt = pt.Elem()
			in[i] = reflect.SliceOf(anyType)
		}
		convs[i] = converterFor(pt)
	}
	wrapped := reflect.FuncOf(in, []reflect.Type{anyType, errorType}, variadic)
	null := []reflect.Value{reflect.Zero(anyType), reflect.Zero(errorType)}
	fail := func(err error) []reflect.Value {
		return []reflect.Value{reflect.Zero(anyType), reflect.ValueOf(&err).Elem()}
	}
	return reflect.MakeFunc(wrapped, func(args []reflect.Value) []reflect.Value {
		call := make([]reflect.Value, 0, len(args))
		for i, a := range args {
			if variadic && i == len(args)-1 {
				for j := range a.Len() {
					rv, isNull, err := convs[i](a.Index(j).Interface())
					if isNull {
						return null
					}
					if err != nil {
						return fail(fmt.Errorf("arg %d: %w", i+j, err))
					}
					call = append(call, rv)
				}
				continue
			}
			rv, isNull, err := convs[i](a.Interface())
			if isNull {
				return null
			}
			if err != nil {
				return fail(fmt.Errorf("arg %d: %w", i, err))
			}
			call = append(call, rv)
		}
		out := v.Call(call)
		if len(out) == 2 && !out[1].IsNil() {
			return fail(out[1].Interface().(error))
		}
		res := reflect.New(anyType).Elem()
		res.Set(out[0])
		return []reflect.Value{res, null[1]}
	}).Interface()
}

// converter turns a non-NULL SQL value into an argument of one parameter
// type. isNull reports a NULL.
type converter func(driver.Value) (rv reflect.Value, isNull bool, err error)

// converterFor mirrors the conversions RegisterFunc applies to typed
// parameters, so wrapping a function changes only what NULL does.
func converterFor(t reflect.Type) converter {
	wrap := func(f func(driver.Value) (reflect.Value, error)) converter {
		return func(v driver.Value) (reflect.Value, bool, error) {
			if v == nil {
				return reflect.Value{}, true, nil
			}
			rv, err := f(v)
			return rv, false, err
		}
	}
	switch t.Kind() {
	case reflect.Interface:
		if t == anyType || t == reflect.TypeFor[driver.Value]() {
			return wrap(func(v driver.Value) (reflect.Value, error) { return reflect.ValueOf(v), nil })
		}
	case reflect.String:
		return wrap(func(v driver.Value) (reflect.Value, error) {
			switch x := v.(type) {
			case string:
				return reflect.ValueOf(x).Convert(t), nil
			case []byte:
				return reflect.ValueOf(string(x)).Convert(t), nil
			case int64:
				return reflect.ValueOf(fmt.Sprintf("%d", x)).Convert(t), nil
			case float64:
				return reflect.ValueOf(fmt.Sprintf("%g", x)).Convert(t), nil
			}
			return reflect.Value{}, fmt.Errorf("cannot convert %T to string", v)
		})
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return wrap(func(v driver.Value) (reflect.Value, error) {
				switch x := v.(type) {
				case []byte:
					return reflect.ValueOf(x).Convert(t), nil
				case string:
					return reflect.ValueOf([]byte(x)).Convert(t), nil
				}
				return reflect.Value{}, fmt.Errorf("cannot convert %T to []byte", v)
			})
		}
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return wrap(func(v driver.Value) (reflect.Value, error) {
			var i int64
			switch x := v.(type) {
			case int64:
				i = x
			case float64:
				i = int64(x)
			case bool:
				if x {
					i = 1
				}
			default:
				return reflect.Value{}, fmt.Errorf("cannot convert %T to integer", v)
			}
			switch t.Kind() {
			case reflect.Bool:
				return reflect.ValueOf(i != 0), nil
			case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				return reflect.ValueOf(uint64(i)).Convert(t), nil
			}
			return reflect.ValueOf(i).Convert(t), nil
		})
	case reflect.Float32, reflect.Float64:
		return wrap(func(v driver.Value) (reflect.Value, error) {
			switch x := v.(type) {
			case float64:
				return reflect.ValueOf(x).Convert(t), nil
			case int64:
				return reflect.ValueOf(float64(x)).Convert(t), nil
			}
			return reflect.Value{}, fmt.Errorf("cannot convert %T to float64", v)
		})
	}
	panic(fmt.Sprintf("strict.Func: unsupported parameter type %v", t))
}
