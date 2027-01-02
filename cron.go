package goserver

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"
)

type TaskFunc func(ctx context.Context) error

type task struct {
	runAt    *time.Time
	fn       TaskFunc
	name     string
	interval time.Duration
}

type CronManager struct {
	ctx     context.Context
	cancel  context.CancelFunc
	logger  *log.Logger
	tasks   []task
	wg      sync.WaitGroup
	mu      sync.Mutex
	started bool
}

func NewCronManager(logger *log.Logger) *CronManager {
	ctx, cancel := context.WithCancel(context.Background())
	if logger == nil {
		logger = log.Default()
	}
	return &CronManager{
		ctx:    ctx,
		cancel: cancel,
		logger: logger,
	}
}

func (c *CronManager) AddIntervalJob(name string, interval time.Duration, fn TaskFunc) {
	if interval <= 0 {
		guardPanic(c.logger, "cron logger", func() { c.logger.Printf("[cron] invalid interval for job %q: %v", name, interval) })
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	newJob := task{
		name:     name,
		interval: interval,
		fn:       fn,
	}

	c.tasks = append(c.tasks, newJob)

	if c.started && c.ctx.Err() == nil {
		c.wg.Add(1)
		go guardPanic(c.logger, "cron scheduler", func() { c.runInterval(newJob) })
		c.logger.Printf("[cron] dynamically started interval job: %s", name)
	}
}

func (c *CronManager) AddDailyJob(name string, timeStr string, fn TaskFunc) error {
	t, err := time.Parse("15:04", timeStr)
	if err != nil {
		return fmt.Errorf("invalid time format, expected HH:MM (e.g. 15:30): %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	newJob := task{
		name:  name,
		runAt: &t,
		fn:    fn,
	}

	c.tasks = append(c.tasks, newJob)

	if c.started && c.ctx.Err() == nil {
		c.wg.Add(1)
		go guardPanic(c.logger, "cron scheduler", func() { c.runDaily(newJob) })
		c.logger.Printf("[cron] dynamically started daily job: %s", name)
	}
	return nil
}

func (c *CronManager) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started || c.ctx.Err() != nil {
		return
	}

	for _, t := range c.tasks {
		c.wg.Add(1)
		job := t
		if job.runAt != nil {
			go guardPanic(c.logger, "cron scheduler", func() { c.runDaily(job) })
		} else {
			go guardPanic(c.logger, "cron scheduler", func() { c.runInterval(job) })
		}
	}

	c.started = true
	c.logger.Printf("[cron] started %d background jobs", len(c.tasks))
}

func (c *CronManager) Stop() {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	guardPanic(c.logger, "cron logger", func() { c.logger.Println("[cron] stopping background jobs...") })
	c.wg.Wait()
	guardPanic(c.logger, "cron logger", func() { c.logger.Println("[cron] all jobs stopped.") })
}

func (c *CronManager) runInterval(t task) {
	defer c.wg.Done()
	ticker := time.NewTicker(t.interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.executeSafely(t)
		}
	}
}

func (c *CronManager) runDaily(t task) {
	defer c.wg.Done()

	for {
		now := time.Now()
		nextRun := time.Date(now.Year(), now.Month(), now.Day(), t.runAt.Hour(), t.runAt.Minute(), 0, 0, now.Location())

		if nextRun.Before(now) {
			nextRun = nextRun.Add(24 * time.Hour)
		}

		durationUntilNextRun := nextRun.Sub(now)
		timer := time.NewTimer(durationUntilNextRun)

		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			c.executeSafely(t)
		}
	}
}

func (c *CronManager) executeSafely(t task) {
	if failure := catchPanic(func() {
		if err := t.fn(c.ctx); err != nil {
			c.logger.Printf("[cron] ERROR in job '%s': %v", t.name, err)
		}
	}); failure != nil {
		reportPanic(c.logger, "cron job "+t.name, failure)
	}
}

func (s *Server) RunAsync(task func()) {
	s.runBackground(task, true)
}
