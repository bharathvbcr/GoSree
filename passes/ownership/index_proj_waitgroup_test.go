package ownership_test

import "testing"

func TestIndexProjConstIndexBoundaries(t *testing.T) {
	runClosureProjSnippet(t, `package p

func sliceDisjointConstIndex() {
	ch := make(chan bool, 1)
	a := make([]int, 2)
	go func() {
		a[0] = 1
		ch <- true
	}()
	_ = a[1]
	<-ch
}

func sliceSameConstIndexRace() {
	ch := make(chan bool, 1)
	a := make([]int, 2)
	go func() {
		a[1] = 1
		ch <- true
	}()
	_ = a[1] // want "SAFE003"
	<-ch
}

func arrayDisjointConstIndex() {
	var a [5]int
	ch := make(chan bool, 1)
	go func() {
		a[0] = 1
		ch <- true
	}()
	a[1] = 2
	<-ch
}

func arraySameConstIndexRace() {
	var a [5]int
	ch := make(chan bool, 1)
	go func() {
		a[1] = 1
		ch <- true
	}()
	a[1] = 2 // want "SAFE003"
	<-ch
}

func arrayDisjointBeforeJoinOverlapAfterJoin() {
	var a [5]int
	ch := make(chan bool, 1)
	go func() {
		_, _ = a[0], a[1]
		ch <- true
	}()
	_, _ = a[2], a[3]
	<-ch
	a[1] = a[0]
}

func sliceResliceHeaderWriteRace() {
	ch := make(chan bool, 1)
	a := make([]float64, 10)
	go func() {
		a[2] = 1.0
		ch <- true
	}()
	a = a[5:10] // want "SAFE003"
	<-ch
}
`)
}

func TestIndexProjCopyRangeBoundaries(t *testing.T) {
	runClosureProjSnippet(t, `package p

func copyHalfOpenDisjointUpper() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	b := make([]int, 10)
	go func() {
		a[5] = 1
		ch <- true
	}()
	copy(a[:5], b[:5])
	<-ch
}

func copyHalfOpenBoundaryOverlap() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	b := make([]int, 10)
	go func() {
		a[4] = 1
		ch <- true
	}()
	copy(a[:5], b[:5]) // want "SAFE003"
	<-ch
}

func copyHalfOpenDisjointLower() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	b := make([]int, 10)
	go func() {
		a[5] = 1
		ch <- true
	}()
	copy(a[6:10], b[:4])
	<-ch
}

func copyHalfOpenLowerOverlap() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	b := make([]int, 10)
	go func() {
		a[6] = 1
		ch <- true
	}()
	copy(a[6:10], b[:4]) // want "SAFE003"
	<-ch
}

func copyFullSliceSrcRace() {
	ch := make(chan bool, 1)
	a := make([]int, 10)
	b := make([]int, 10)
	go func() {
		b[5] = 1
		ch <- true
	}()
	copy(a, b) // want "SAFE003"
	<-ch
}

func copyStringDstRace() {
	ch := make(chan bool, 1)
	a := make([]byte, 10)
	go func() {
		a[7] = 1
		ch <- true
	}()
	copy(a, "qwertyqwerty") // want "SAFE003"
	<-ch
}

func copyPointerSliceDisjoint() {
	ch := make(chan bool, 1)
	a := make([]*int, 10)
	b := make([]*int, 10)
	go func() {
		a[5] = new(int)
		ch <- true
	}()
	copy(a[:5], b[:5])
	<-ch
}

func copyPointerSliceOverlapRace() {
	ch := make(chan bool, 1)
	a := make([]*int, 10)
	b := make([]*int, 10)
	go func() {
		b[5] = new(int)
		ch <- true
	}()
	copy(a, b) // want "SAFE003" "SAFE003"
	<-ch
}
`)
}

func TestLoopWaitGroupJoinsAndGuardrails(t *testing.T) {
	runClosureProjSnippet(t, `package p

import "sync"

func singleIterLoopOK() {
	var x int
	_ = x
	var wg sync.WaitGroup
	n := 1
	for i := 0; i < n; i++ {
		wg.Add(1)
		j := i
		go func() {
			x = j
			wg.Done()
		}()
	}
	wg.Wait()
}

func multiIterSharedScalarRace() {
	var x int
	_ = x
	var wg sync.WaitGroup
	n := 2
	for i := 0; i < n; i++ {
		wg.Add(1)
		j := i
		go func() { // want "SAFE003"
			x = j
			wg.Done()
		}()
	}
	wg.Wait()
}

func loopDisjointArrayParamOK() {
	const P = 4
	var data [P]int
	var wg sync.WaitGroup
	wg.Add(P)
	for p := 0; p < P; p++ {
		go func(p int) {
			data[p]++
			wg.Done()
		}(p)
	}
	wg.Wait()
	_ = data[0]
}

func loopDisjointSliceRuntimeBoundOK(n int) {
	data := make([]int, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for p := 0; p < n; p++ {
		go func(p int) {
			data[p] = p
			wg.Done()
		}(p)
	}
	wg.Wait()
	_ = data[0]
}

func loopDisjointGo122CaptureOK() {
	const P = 4
	var data [P]int
	var wg sync.WaitGroup
	wg.Add(P)
	for p := 0; p < P; p++ {
		go func() {
			data[p]++
			wg.Done()
		}()
	}
	wg.Wait()
	_ = data[0]
}

func loopSharedIndexVarRace() {
	const P = 4
	var data [P]int
	var wg sync.WaitGroup
	wg.Add(P)
	var p int
	for p = 0; p < P; p++ { // want "SAFE003"
		go func() { // want "SAFE003"
			data[p]++
			wg.Done()
		}()
	}
	wg.Wait()
}

func loopConstIndexWriteRace() {
	const P = 4
	var data [P]int
	var wg sync.WaitGroup
	wg.Add(P)
	for p := 0; p < P; p++ {
		go func(p int) { // want "SAFE003"
			data[0] = p
			wg.Done()
		}(p)
	}
	wg.Wait()
}

func loopWrappingUint8Race() {
	var data [256]int
	var wg sync.WaitGroup
	for p := uint8(0); p <= 255; p++ {
		wg.Add(1)
		go func(p uint8) { // want "SAFE003"
			data[p]++
			wg.Done()
		}(p)
	}
	wg.Wait()
}

func outerReuseSafe() {
	const P = 3
	var data [P]int
	var wg sync.WaitGroup
	for try := 0; try < 3; try++ {
		wg.Add(P)
		for p := 0; p < P; p++ {
			go func(p int) {
				data[p]++
				wg.Done()
			}(p)
		}
		wg.Wait()
		for p := 0; p < P; p++ {
			data[p]++
		}
	}
}

func outerReuseWithJoinedWaiterSafe() {
	const P = 3
	var data [P]int
	var wg sync.WaitGroup
	for try := 0; try < 3; try++ {
		wg.Add(P)
		for p := 0; p < P; p++ {
			go func(p int) {
				data[p]++
				wg.Done()
			}(p)
		}
		done := make(chan bool)
		go func() {
			wg.Wait()
			for p := 0; p < P; p++ {
				data[p]++
			}
			done <- true
		}()
		wg.Wait()
		<-done
		for p := 0; p < P; p++ {
			data[p]++
		}
	}
}

func outerReuseUnjoinedWaiterRace() {
	const P = 3
	const T = 3
	done := make(chan bool, T)
	var wg sync.WaitGroup
	for try := 0; try < T; try++ {
		var data [P]int
		wg.Add(P)
		for p := 0; p < P; p++ {
			go func(p int) { // want "SAFE003"
				data[p]++
				wg.Done()
			}(p)
		}
		go func() {
			wg.Wait()
			for p := 0; p < P; p++ {
				data[p]++
			}
			done <- true
		}()
		wg.Wait()
	}
	for try := 0; try < T; try++ {
		<-done
	}
}

func readOnlyWaiterLoopSafe() {
	const P = 3
	var data [P]int
	done := make(chan bool, P)
	var wg sync.WaitGroup
	wg.Add(P)
	for p := 0; p < P; p++ {
		go func(p int) {
			data[p] = 42
			wg.Done()
		}(p)
	}
	for p := 0; p < P; p++ {
		go func() {
			wg.Wait()
			for p1 := 0; p1 < P; p1++ {
				_ = data[p1]
			}
			done <- true
		}()
	}
	for p := 0; p < P; p++ {
		<-done
	}
}

func writingWaiterLoopRace() {
	const P = 3
	var data [P]int
	done := make(chan bool, P)
	var wg sync.WaitGroup
	wg.Add(P)
	for p := 0; p < P; p++ {
		go func(p int) {
			data[p] = 42
			wg.Done()
		}(p)
	}
	for p := 0; p < P; p++ {
		go func() { // want "SAFE003"
			wg.Wait()
			for p1 := 0; p1 < P; p1++ {
				data[p1]++
			}
			done <- true
		}()
	}
	for p := 0; p < P; p++ {
		<-done
	}
}
`)
}
