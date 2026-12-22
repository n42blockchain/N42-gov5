// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package log

import (
	"fmt"
	"os"
	"sync"

	"github.com/go-stack/stack"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"
)

// Note: We only use the 'terminal' logger from root.go to avoid duplicate output.
// The standard logger (logrus.StandardLogger()) is not used to prevent double logging.

type logger struct {
	ctx     []interface{}
	mapPool sync.Pool
}

func (l *logger) newMap() map[string]interface{} {
	m, ok := l.mapPool.Get().(map[string]interface{})
	if ok {
		return m
	}

	return map[string]interface{}{}
}

func (l *logger) returnMap(m map[string]interface{}) {
	clear(m)
	l.mapPool.Put(m)
}

func (l *logger) write(msg string, lvl Lvl, ctx []interface{}, skip int) {
	// Map LvlCrit (0) to FatalLevel (1) to avoid logrus panic behavior
	logrusLvl := logrus.Level(lvl)
	if lvl == LvlCrit {
		logrusLvl = logrus.FatalLevel
	}

	if !terminal.IsLevelEnabled(logrusLvl) {
		return
	}

	field := l.newMap()
	defer l.returnMap(field)

	field["prefix"] = fmt.Sprintf("%k", stack.Caller(skip))
	merged := newContext(l.ctx, ctx)
	for i := 0; i < len(merged); i += 2 {
		k, ok := merged[i].(string)
		if !ok {
			continue
		}
		if s, ok := merged[i+1].(TerminalStringer); ok {
			field[k] = s.TerminalString()
		} else if u, ok := merged[i+1].(*uint256.Int); ok && u != nil {
			field[k] = jsonHexU256{u}
		} else {
			field[k] = merged[i+1]
		}
	}

	terminal.WithFields(field).Log(logrusLvl, msg)
}

func (l *logger) New(ctx ...interface{}) Logger {
	return &logger{ctx: newContext(l.ctx, ctx)}
}

func newContext(prefix []interface{}, suffix []interface{}) []interface{} {
	normalizedSuffix := normalize(suffix)
	newCtx := make([]interface{}, len(prefix)+len(normalizedSuffix))
	n := copy(newCtx, prefix)
	copy(newCtx[n:], normalizedSuffix)
	return newCtx
}

func (l *logger) Trace(msg string, ctx ...interface{}) {
	l.write(msg, LvlTrace, ctx, skipLevel)
}

func (l *logger) Debug(msg string, ctx ...interface{}) {
	l.write(msg, LvlDebug, ctx, skipLevel)
}

func (l *logger) Info(msg string, ctx ...interface{}) {
	l.write(msg, LvlInfo, ctx, skipLevel)
}

func (l *logger) Warn(msg string, ctx ...interface{}) {
	l.write(msg, LvlWarn, ctx, skipLevel)
}

func (l *logger) Error(msg string, ctx ...interface{}) {
	l.write(msg, LvlError, ctx, skipLevel)
}

func (l *logger) Crit(msg string, ctx ...interface{}) {
	l.write(msg, LvlFatal, ctx, skipLevel)
	os.Exit(1)
}

func normalize(ctx []interface{}) []interface{} {
	// if the caller passed a Ctx object, then expand it
	if len(ctx) == 1 {
		if ctxMap, ok := ctx[0].(Ctx); ok {
			ctx = ctxMap.toArray()
		}
	}

	// ctx needs to be even because it's a series of key/value pairs
	// no one wants to check for errors on logging functions,
	// so instead of erroring on bad input, we'll just make sure
	// that things are the right length and users can fix bugs
	// when they see the output looks wrong
	if len(ctx)%2 != 0 {
		ctx = append(ctx, nil)
	}

	return ctx
}

// Ctx is a map of key/value pairs to pass as context to a log function
// Use this only if you really need greater safety around the arguments you pass
// to the logging functions.
type Ctx map[string]interface{}

func (c Ctx) toArray() []interface{} {
	arr := make([]interface{}, len(c)*2)

	i := 0
	for k, v := range c {
		arr[i] = k
		arr[i+1] = v
		i += 2
	}

	return arr
}

// jsonHexU256 keeps a *uint256.Int log field rendering as it did under
// holiman/uint256 v1.2: the JSON formatter emits the quoted 0x hex string
// (v1.3 MarshalJSON is decimal). The embedded pointer keeps Format promoted,
// so the text and pretty formatters (%v) print the decimal value as before.
type jsonHexU256 struct{ *uint256.Int }

func (v jsonHexU256) MarshalJSON() ([]byte, error) {
	return []byte(`"` + v.Hex() + `"`), nil
}

func (v jsonHexU256) MarshalText() ([]byte, error) {
	return []byte(v.Hex()), nil
}
