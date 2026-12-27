/*
 *
 * Copyright 2017 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package bufconn

import (
	"fmt"
	"io"
	"net"
	"reflect"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc/internal/grpctest"
)

type s struct {
	grpctest.Tester
}

func Test(t *testing.T) {
	grpctest.RunSubTests(t, s{})
}

func testRW(r io.Reader, w io.Writer) error {
	for i := 0; i < 20; i++ {
		d := make([]byte, i)
		for j := 0; j < i; j++ {
			d[j] = byte(i - j)
		}
		var rn int
		var rerr error
		b := make([]byte, i)
		done := make(chan struct{})
		go func() {
			for rn < len(b) && rerr == nil {
				var x int
				x, rerr = r.Read(b[rn:])
				rn += x
			}
			close(done)
		}()
		wn, werr := w.Write(d)
		if wn != i || werr != nil {
			return fmt.Errorf("%v: w.Write(%v) = %v, %v; want %v, nil", i, d, wn, werr, i)
		}
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			return fmt.Errorf("%v: r.Read never returned", i)
		}
		if rn != i || rerr != nil {
			return fmt.Errorf("%v: r.Read = %v, %v; want %v, nil", i, rn, rerr, i)
		}
		if !reflect.DeepEqual(b, d) {
			return fmt.Errorf("%v: r.Read read %v; want %v", i, b, d)
		}
	}
	return nil
}

func (s) TestPipe(t *testing.T) {
	p := newPipe(10)
	if err := testRW(p, p); err != nil {
		t.Fatal(err)
	}
}

func (s) TestPipeClose(t *testing.T) {
	p := newPipe(10)
	p.Close()
	if _, err := p.Write(nil); err != io.ErrClosedPipe {
		t.Fatalf("p.Write = _, %v; want _, %v", err, io.ErrClosedPipe)
	}
	if _, err := p.Read(nil); err != io.ErrClosedPipe {
		t.Fatalf("p.Read = _, %v; want _, %v", err, io.ErrClosedPipe)
	}
}

func (s) TestConn(t *testing.T) {
	p1, p2 := newPipe(10), newPipe(10)
	c1, c2 := &conn{p1, p2}, &conn{p2, p1}

	if err := testRW(c1, c2); err != nil {
		t.Fatal(err)
	}
	if err := testRW(c2, c1); err != nil {
		t.Fatal(err)
	}
}

func (s) TestConnCloseWithData(t *testing.T) {
	lis := Listen(7)
	errChan := make(chan error, 1)
	var lisConn net.Conn
	go func() {
		var err error
		if lisConn, err = lis.Accept(); err != nil {
			errChan <- err
		}
		close(errChan)
	}()
	dialConn, err := lis.Dial()
	if err != nil {
		t.Fatalf("Dial error: %v", err)
	}
	if err := <-errChan; err != nil {
		t.Fatalf("Listen error: %v", err)
	}

	// Write some data on both sides of the connection.
	n, err := dialConn.Write([]byte("hello"))
	if n != 5 || err != nil {
		t.Fatalf("dialConn.Write([]byte{\"hello\"}) = %v, %v; want 5, <nil>", n, err)
	}
	n, err = lisConn.Write([]byte("hello"))
	if n != 5 || err != nil {
		t.Fatalf("lisConn.Write([]byte{\"hello\"}) = %v, %v; want 5, <nil>", n, err)
	}

	// Close dial-side; writes from either side should fail.
	dialConn.Close()
	if _, err := lisConn.Write([]byte("hello")); err != io.ErrClosedPipe {
		t.Fatalf("lisConn.Write() = _, <nil>; want _, <non-nil>")
	}
	if _, err := dialConn.Write([]byte("hello")); err != io.ErrClosedPipe {
		t.Fatalf("dialConn.Write() = _, <nil>; want _, <non-nil>")
	}

	// Read from both sides; reads on lisConn should work, but dialConn should
	// fail.
	buf := make([]byte, 6)
	if _, err := dialConn.Read(buf); err != io.ErrClosedPipe {
		t.Fatalf("dialConn.Read(buf) = %v, %v; want _, io.ErrClosedPipe", n, err)
	}
	n, err = lisConn.Read(buf)
	if n != 5 || err != nil {
		t.Fatalf("lisConn.Read(buf) = %v, %v; want 5, <nil>", n, err)
	}
}

func (s) TestListener(t *testing.T) {
	l := Listen(7)
	var s net.Conn
	var serr error
	done := make(chan struct{})
	go func() {
		s, serr = l.Accept()
		close(done)
	}()
	c, cerr := l.Dial()
	<-done
	if cerr != nil || serr != nil {
		t.Fatalf("cerr = %v, serr = %v; want nil, nil", cerr, serr)
	}
	if err := testRW(c, s); err != nil {
		t.Fatal(err)
	}
	if err := testRW(s, c); err != nil {
		t.Fatal(err)
	}
}

func (s) TestCloseWhileDialing(t *testing.T) {
	l := Listen(7)
	var c net.Conn
	var err error
	done := make(chan struct{})
	go func() {
		c, err = l.Dial()
		close(done)
	}()
	l.Close()
	<-done
	if c != nil || err != errClosed {
		t.Fatalf("c, err = %v, %v; want nil, %v", c, err, errClosed)
	}
}

func (s) TestCloseWhileAccepting(t *testing.T) {
	l := Listen(7)
	var c net.Conn
	var err error
	done := make(chan struct{})
	go func() {
		c, err = l.Accept()
		close(done)
	}()
	l.Close()
	<-done
	if c != nil || err != errClosed {
		t.Fatalf("c, err = %v, %v; want nil, %v", c, err, errClosed)
	}
}

func (s) TestDeadline(t *testing.T) {
	sig := make(chan error, 2)
	blockingWrite := func(conn net.Conn) {
		_, err := conn.Write([]byte("0123456789"))
		sig <- err
	}

	blockingRead := func(conn net.Conn) {
		_, err := conn.Read(make([]byte, 10))
		sig <- err
	}

	p1, p2 := newPipe(5), newPipe(5)
	c1, c2 := &conn{p1, p1}, &conn{p2, p2}
	defer c1.Close()
	defer c2.Close()

	// Test with deadline
	c1.SetWriteDeadline(time.Now())

	go blockingWrite(c1)
	select {
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Write timeout timed out, c = %v", c1)
	case err := <-sig:
		if netErr, ok := err.(net.Error); ok {
			if !netErr.Timeout() {
				t.Fatalf("Write returned unexpected error, c = %v, err = %v", c1, netErr)
			}
		} else {
			t.Fatalf("Write returned unexpected error, c = %v, err = %v", c1, err)
		}
	}

	c2.SetReadDeadline(time.Now())

	go blockingRead(c2)
	select {
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Read timeout timed out, c = %v", c2)
	case err := <-sig:
		if netErr, ok := err.(net.Error); ok {
			if !netErr.Timeout() {
				t.Fatalf("Read returned unexpected error, c = %v, err = %v", c2, netErr)
			}
		} else {
			t.Fatalf("Read returned unexpected error, c = %v, err = %v", c2, err)
		}
	}

	// Test timing out pending reads/writes
	c1.SetWriteDeadline(time.Time{})
	c2.SetReadDeadline(time.Time{})

	go blockingWrite(c1)
	select {
	case <-time.After(100 * time.Millisecond):
	case err := <-sig:
		t.Fatalf("Write returned before timeout, err = %v", err)
	}

	c1.SetWriteDeadline(time.Now())
	select {
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Write timeout timed out, c = %v", c1)
	case err := <-sig:
		if netErr, ok := err.(net.Error); ok {
			if !netErr.Timeout() {
				t.Fatalf("Write returned unexpected error, c = %v, err = %v", c1, netErr)
			}
		} else {
			t.Fatalf("Write returned unexpected error, c = %v, err = %v", c1, err)
		}
	}

	go blockingRead(c2)
	select {
	case <-time.After(100 * time.Millisecond):
	case err := <-sig:
		t.Fatalf("Read returned before timeout, err = %v", err)
	}

	c2.SetReadDeadline(time.Now())
	select {
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Read timeout timed out, c = %v", c2)
	case err := <-sig:
		if netErr, ok := err.(net.Error); ok {
			if !netErr.Timeout() {
				t.Fatalf("Read returned unexpected error, c = %v, err = %v", c2, netErr)
			}
		} else {
			t.Fatalf("Read returned unexpected error, c = %v, err = %v", c2, err)
		}
	}

	// Test non-blocking read/write
	c1, c2 = &conn{p1, p2}, &conn{p2, p1}

	c1.SetWriteDeadline(time.Now().Add(10 * time.Second))
	c2.SetReadDeadline(time.Now().Add(10 * time.Second))

	// Not blocking here
	go blockingWrite(c1)
	go blockingRead(c2)

	// Read response from both routines
	for i := 0; i < 2; i++ {
		select {
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("Read/Write timed out, c1 = %v, c2 = %v", c1, c2)
		case err := <-sig:
			if err != nil {
				t.Fatalf("Read/Write failed to complete, c1 = %v, c2 = %v, err = %v", c1, c2, err)
			}
		}
	}
}

func (s) TestDeadlineClearAndExtend(t *testing.T) {
	dirs := []struct {
		name        string
		init        func(c1 *conn) error
		setDeadline func(c1 *conn, tm time.Time) error
		blockedOp   func(c1 *conn, buf []byte) error
		unblock     func(c2 *conn, buf []byte) error
	}{
		{
			name:        "read",
			init:        func(*conn) error { return nil },
			setDeadline: func(c1 *conn, tm time.Time) error { return c1.SetReadDeadline(tm) },
			blockedOp: func(c1 *conn, buf []byte) error {
				_, err := c1.Read(buf)
				return err
			},
			unblock: func(c2 *conn, _ []byte) error {
				_, err := c2.Write([]byte("a"))
				return err
			},
		},
		{
			name: "write",
			init: func(c1 *conn) error {
				// Fill the 1-byte write pipe so subsequent writes block until c2 reads.
				_, err := c1.Write([]byte("x"))
				return err
			},
			setDeadline: func(c1 *conn, tm time.Time) error { return c1.SetWriteDeadline(tm) },
			blockedOp: func(c1 *conn, _ []byte) error {
				_, err := c1.Write([]byte("a"))
				return err
			},
			unblock: func(c2 *conn, buf []byte) error {
				_, err := c2.Read(buf)
				return err
			},
		},
	}

	initials := []struct {
		name  string
		iters int
		apply func(i int, set func(time.Time) error) error
	}{
		{
			name:  "past",
			iters: 100,
			apply: func(_ int, set func(time.Time) error) error {
				return set(time.Now().Add(-time.Second))
			},
		},
		{
			name:  "short_future",
			iters: 60,
			apply: func(i int, set func(time.Time) error) error {
				d := time.Duration(1+i%10) * time.Microsecond
				if err := set(time.Now().Add(d)); err != nil {
					return err
				}
				time.Sleep(d)
				return nil
			},
		},
	}

	nexts := []struct {
		name string
		time func() time.Time
	}{
		{name: "clear", time: func() time.Time { return time.Time{} }},
		{name: "extend", time: func() time.Time { return time.Now().Add(time.Hour) }},
	}

	for _, dir := range dirs {
		for _, initCase := range initials {
			for _, next := range nexts {
				name := fmt.Sprintf("%s_%s_%s", dir.name, initCase.name, next.name)
				t.Run(name, func(t *testing.T) {
					p1, p2 := newPipe(1), newPipe(1)
					c1, c2 := &conn{p1, p2}, &conn{p2, p1}
					defer c1.Close()
					defer c2.Close()

					// Clearing a deadline on a fresh connection (including repeated calls)
					// should be safe.
					if err := dir.setDeadline(c1, time.Time{}); err != nil {
						t.Fatalf("first SetDeadline(zero) failed: %v", err)
					}
					if err := dir.setDeadline(c1, time.Time{}); err != nil {
						t.Fatalf("second SetDeadline(zero) failed: %v", err)
					}
					if err := dir.init(c1); err != nil {
						t.Fatalf("init failed: %v", err)
					}

					buf := make([]byte, 1)
					set := func(tm time.Time) error { return dir.setDeadline(c1, tm) }
					for i := 0; i < initCase.iters; i++ {
						if err := initCase.apply(i, set); err != nil {
							t.Fatalf("iter %d: initial deadline failed: %v", i, err)
						}
						if err := set(next.time()); err != nil {
							t.Fatalf("iter %d: next deadline failed: %v", i, err)
						}

						errCh := make(chan error, 1)
						go func() {
							errCh <- dir.blockedOp(c1, buf)
						}()

						// Yield so any stale timer callback gets a chance to run before
						// the peer unblocks the operation.
						runtime.Gosched()

						if err := dir.unblock(c2, buf); err != nil {
							t.Fatalf("iter %d: peer unblock failed: %v", i, err)
						}
						if err := <-errCh; err != nil {
							t.Fatalf("iter %d: %s failed after %s->%s: %v", i, dir.name, initCase.name, next.name, err)
						}
					}
				})
			}
		}
	}
}

func (s) TestDeadlineFutureExpiration(t *testing.T) {
	p1, p2 := newPipe(1), newPipe(1)
	c1, c2 := &conn{p1, p2}, &conn{p2, p1}
	defer c1.Close()
	defer c2.Close()

	// Fill c1's write pipe so the write below blocks until its deadline fires.
	if _, err := c1.Write([]byte("x")); err != nil {
		t.Fatalf("initial c1.Write failed: %v", err)
	}

	const dur = 20 * time.Millisecond
	if err := c1.SetDeadline(time.Now().Add(dur)); err != nil {
		t.Fatalf("c1.SetDeadline failed: %v", err)
	}

	readErrCh := make(chan error, 1)
	go func() {
		_, err := c1.Read(make([]byte, 1))
		readErrCh <- err
	}()
	writeErrCh := make(chan error, 1)
	go func() {
		_, err := c1.Write([]byte("y"))
		writeErrCh <- err
	}()

	for _, tc := range []struct {
		name string
		ch   <-chan error
	}{
		{name: "Read", ch: readErrCh},
		{name: "Write", ch: writeErrCh},
	} {
		select {
		case err := <-tc.ch:
			if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
				t.Fatalf("c1.%s returned %v; want timeout net.Error", tc.name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("c1.%s did not time out after %v", tc.name, dur)
		}
	}

	p1.mu.Lock()
	rTimer := p1.rdeadline.timer
	p1.mu.Unlock()
	if rTimer != nil {
		t.Fatalf("p1.rdeadline.timer = %v; want nil after expiration", rTimer)
	}

	p2.mu.Lock()
	wTimer := p2.wdeadline.timer
	p2.mu.Unlock()
	if wTimer != nil {
		t.Fatalf("p2.wdeadline.timer = %v; want nil after expiration", wTimer)
	}
}

func (s) TestDeadlinePastImmediate(t *testing.T) {
	p1, p2 := newPipe(1), newPipe(1)
	c1, c2 := &conn{p1, p2}, &conn{p2, p1}
	defer c1.Close()
	defer c2.Close()

	// Empty pipe with past read deadline should time out immediately.
	if err := c1.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline failed: %v", err)
	}
	p1.mu.Lock()
	rTimedOut, rTimer := p1.rdeadline.timedout, p1.rdeadline.timer
	p1.mu.Unlock()
	if !rTimedOut || rTimer != nil {
		t.Fatalf("after past SetReadDeadline: timedout=%v, timer=%v; want true, nil", rTimedOut, rTimer)
	}
	_, err := c1.Read(make([]byte, 1))
	if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("c1.Read returned %v; want timeout net.Error", err)
	}

	// Full pipe with past write deadline should time out immediately.
	if _, err := c1.Write([]byte("x")); err != nil {
		t.Fatalf("initial c1.Write failed: %v", err)
	}
	if err := c1.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline failed: %v", err)
	}
	p2.mu.Lock()
	wTimedOut, wTimer := p2.wdeadline.timedout, p2.wdeadline.timer
	p2.mu.Unlock()
	if !wTimedOut || wTimer != nil {
		t.Fatalf("after past SetWriteDeadline: timedout=%v, timer=%v; want true, nil", wTimedOut, wTimer)
	}
	_, err = c1.Write([]byte("y"))
	if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("c1.Write returned %v; want timeout net.Error", err)
	}

	// Verify SetDeadline(zero) restores normal reads and writes.
	if err := c1.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("SetDeadline(zero) failed: %v", err)
	}
	buf := make([]byte, 1)
	if _, err := c2.Read(buf); err != nil {
		t.Fatalf("c2.Read failed: %v", err)
	}
	if _, err := c1.Write([]byte("z")); err != nil {
		t.Fatalf("c1.Write after clearing deadline failed: %v", err)
	}
	if _, err := c2.Read(buf); err != nil || buf[0] != 'z' {
		t.Fatalf("c2.Read = %q, %v; want \"z\", nil", buf, err)
	}
}

func (s) TestDeadlineStoppedOnClose(t *testing.T) {
	p1, p2 := newPipe(1), newPipe(1)
	c1, c2 := &conn{p1, p2}, &conn{p2, p1}
	defer c2.Close()

	checkNoTimers := func(phase string) {
		t.Helper()
		for _, tc := range []struct {
			name string
			p    *pipe
		}{
			{name: "p1", p: p1},
			{name: "p2", p: p2},
		} {
			tc.p.mu.Lock()
			rTimer, wTimer := tc.p.rdeadline.timer, tc.p.wdeadline.timer
			tc.p.mu.Unlock()
			if rTimer != nil || wTimer != nil {
				t.Fatalf("%s (%s): rtimer=%v, wtimer=%v; want nil, nil", phase, tc.name, rTimer, wTimer)
			}
		}
	}

	if err := c1.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("c1.SetDeadline failed: %v", err)
	}
	if err := c2.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("c2.SetDeadline failed: %v", err)
	}
	if err := c1.Close(); err != nil {
		t.Fatalf("c1.Close failed: %v", err)
	}
	checkNoTimers("after c1.Close")

	// Setting deadlines after Close/closeWrite should not start new timers.
	if err := c1.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("c1.SetDeadline after Close failed: %v", err)
	}
	if err := c2.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("c2.SetDeadline after peer Close failed: %v", err)
	}
	checkNoTimers("after SetDeadline on closed pipes")
}
