package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/coalaura/contain/internal/cache"
	"github.com/coalaura/contain/internal/sessionlog"
	"golang.org/x/sys/unix"
)

func runCacheHelper(serving bool) error {
	if !serving {
		return startGuestService("--serve-cache")
	}

	ready := os.NewFile(3, "ready")
	defer ready.Close()

	err := serveCache(ready)
	if err != nil {
		fmt.Fprintln(ready, err)
	}

	return err
}

func serveCache(ready *os.File) error {
	file, err := os.Open("/run/contain-cache.json")
	if err != nil {
		return err
	}

	startup := cache.StartupConfig{Config: cache.DefaultConfig()}

	err = json.NewDecoder(file).Decode(&startup)
	file.Close()

	if err != nil {
		return err
	}

	config := startup.Config

	err = config.Validate()
	if err != nil {
		return err
	}

	if !config.Enabled {
		_, err = io.WriteString(ready, "ready\n")
		return err
	}

	lock, err := os.OpenFile("/run/contain-cache.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}

	defer lock.Close()

	err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		_, err = io.WriteString(ready, "ready\n")
		return err
	}

	if err != nil {
		return err
	}

	capacity, err := cache.Capacity()
	if err != nil {
		return err
	}

	stores := config.Stores()

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		_, _, err = store.Policy.Limits(capacity)
		if err != nil {
			return fmt.Errorf("machine.cache.types.%s: %w", store.Name, err)
		}
	}

	err = os.Rename("/run/contain-cache.log", "/run/contain-cache.1.log")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	logger, err := sessionlog.New("/run", "contain-cache.log", 1<<20)
	if err != nil {
		return err
	}

	defer logger.Close()

	if !startup.Maintained {
		maintainCaches(config, logger, cache.GuestStartup)
	}

	_, err = io.WriteString(ready, "ready\n")
	ready.Close()

	if err != nil {
		return err
	}

	interval, err := time.ParseDuration(config.Interval)
	if err != nil {
		return err
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		maintainCaches(config, logger, cache.Runtime)
	}

	return nil
}

func maintainCaches(config cache.Config, logger io.Writer, mode cache.Mode) {
	// Capacity is sampled each pass so percentage budgets follow disk growth.
	capacity, err := cache.Capacity()
	if err != nil {
		fmt.Fprintf(logger, "%s capacity: %v\n", time.Now().UTC().Format(time.RFC3339), err)

		return
	}

	stores := config.Stores()

	for _, store := range stores {
		if !store.Policy.Enabled {
			continue
		}

		result, cleanErr := cache.Clean(store, capacity, mode)
		if cleanErr != nil {
			fmt.Fprintf(logger, "%s %s: %v\n", time.Now().UTC().Format(time.RFC3339), store.Name, cleanErr)

			continue
		}

		if result.Removed > 0 || result.Deferred != "" {
			fmt.Fprintf(logger, "%s %s: removed=%d before=%d after=%d target=%d deferred=%q\n", time.Now().UTC().Format(time.RFC3339), store.Name, result.Removed, result.Before, result.After, result.Target, result.Deferred)
		}
	}
}
