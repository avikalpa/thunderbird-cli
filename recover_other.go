//go:build !linux

package main

import (
	"errors"
	"os"
)

// Writing needs proof that no mail client holds the folder, which tb can only
// get on Linux. The report works everywhere.

const recoverUnsupported = "tb can only check that no mail client holds the folder on Linux"

func fileHolders(Profile, []string, bool) []string { return []string{recoverUnsupported} }

func holdProfile(Profile) (func(), error) { return nil, errors.New(recoverUnsupported) }

func preserveOwnerAndMode(*os.File, os.FileInfo) error { return errors.New(recoverUnsupported) }
