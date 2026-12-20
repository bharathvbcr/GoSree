package helpers

import "sync"

func CloseChan(c chan int) { // want CloseChan:"syncproto\\(\\[2\\]\\)"
	close(c)
}

func SendChan(c chan int, v int) { // want SendChan:"syncproto\\(\\[1 0\\]\\)"
	c <- v
}

func ResetMutex(mu *sync.Mutex) { // want ResetMutex:"syncproto\\(\\[4\\]\\)"
	*mu = sync.Mutex{}
}

func AddWG(wg *sync.WaitGroup) { // want AddWG:"syncproto\\(\\[8\\]\\)"
	wg.Add(1)
}

func WaitWG(wg *sync.WaitGroup) { // want WaitWG:"syncproto\\(\\[32\\]\\)"
	wg.Wait()
}
