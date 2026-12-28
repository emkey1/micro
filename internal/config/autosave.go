package config

import "time"

// AutoSave is the timer that says when an editor saves what it has open.
type AutoSave struct {
	Ticks chan bool

	seconds chan float64
	stop    chan struct{}
	done    chan struct{}
}

// Saver is the timer of the editor that runs, if it has been started.
var Saver *AutoSave

func SetAutoTime(a float64) {
	if Saver == nil {
		return
	}
	select {
	case Saver.seconds <- a:
		return
	default:
	}
	// Replace stale pending values instead of blocking shutdown paths.
	select {
	case <-Saver.seconds:
	default:
	}
	select {
	case Saver.seconds <- a:
	default:
	}
}

func StartAutoSave() {
	StopAutoSave()

	Saver = &AutoSave{
		Ticks:   make(chan bool),
		seconds: make(chan float64, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go Saver.run()
}

func (s *AutoSave) run() {
	defer close(s.done)
	var a float64
	var t *time.Timer
	var elapsed <-chan time.Time
	for {
		select {
		case <-s.stop:
			if t != nil {
				t.Stop()
			}
			return
		case a = <-s.seconds:
			if t != nil {
				t.Stop()
				for len(elapsed) > 0 {
					<-elapsed
				}
			}
			if a > 0 {
				if t != nil {
					t.Reset(time.Duration(a * float64(time.Second)))
				} else {
					t = time.NewTimer(time.Duration(a * float64(time.Second)))
					elapsed = t.C
				}
			}
		case <-elapsed:
			if a > 0 {
				t.Reset(time.Duration(a * float64(time.Second)))
				select {
				case s.Ticks <- true:
				case <-s.stop:
					return
				}
			}
		}
	}
}

func StopAutoSave() {
	if Saver == nil {
		return
	}
	close(Saver.stop)
	<-Saver.done
	Saver = nil
}
