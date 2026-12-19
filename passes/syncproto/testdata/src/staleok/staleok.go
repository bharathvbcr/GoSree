package staleok

func ActiveSyncProtoSuppression() {
	c := make(chan int, 1)
	go func() {
		//gosree:unsafe intentional suppression tested with safestale
		close(c)
	}()
	c <- 1
}

func StaleSuppression() {
	//gosree:unsafe nothing to mute here // want "SAFE007: stale escape hatch"
	x := 1
	_ = x
}
