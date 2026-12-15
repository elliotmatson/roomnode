//go:build !linux

package main

import "errors"

func pin() error          { return nil }
func hardRestart() error  { return errors.New("not supported") }
func hardPowerOff() error { return errors.New("not supported") }
