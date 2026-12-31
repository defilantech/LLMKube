//go:build darwin

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package agent

import (
	"errors"
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
)

const (
	// kCFStringEncodingUTF8 (<CoreFoundation/CFString.h>).
	cfStringEncodingUTF8 = 0x08000100
	// kIOPMAssertionLevelOn (<IOKit/pwr_mgt/IOPMLib.h>).
	ioPMAssertionLevelOn = 255
	// kIOPMAssertionNameKey (<IOKit/pwr_mgt/IOPMLib.h>).
	ioPMAssertionNameKey = "AssertName"
)

// ioPMAssertionTypes are the assertion types the agent holds together.
// PreventUserIdleSystemSleep stops idle sleep on any power source but has no
// effect in dark wake. PreventSystemSleep (caffeinate -s) also keeps a Mac on
// AC power out of the maintenance sleep that follows a dark wake, which is how
// a headless Mac with its display off goes back to sleep.
var ioPMAssertionTypes = []string{"PreventUserIdleSystemSleep", "PreventSystemSleep"}

// ioKitFunctions are the CoreFoundation and IOKit functions an IOKit power
// assertion calls.
type ioKitFunctions struct {
	cfStringCreateWithCString   func(allocator uintptr, cString string, encoding uint32) uintptr
	cfRelease                   func(cf uintptr)
	ioPMAssertionCreateWithName func(assertionType uintptr, level uint32, name uintptr, assertionID *uint32) int32
	ioPMAssertionSetProperty    func(assertionID uint32, property, value uintptr) int32
	ioPMAssertionRelease        func(assertionID uint32) int32
}

// loadIOKitFunctions loads CoreFoundation and IOKit once.
var loadIOKitFunctions = sync.OnceValues(func() (*ioKitFunctions, error) {
	coreFoundation, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
		purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("load CoreFoundation: %w", err)
	}
	ioKit, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("load IOKit: %w", err)
	}
	functions := &ioKitFunctions{}
	purego.RegisterLibFunc(&functions.cfStringCreateWithCString, coreFoundation, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&functions.cfRelease, coreFoundation, "CFRelease")
	purego.RegisterLibFunc(&functions.ioPMAssertionCreateWithName, ioKit, "IOPMAssertionCreateWithName")
	purego.RegisterLibFunc(&functions.ioPMAssertionSetProperty, ioKit, "IOPMAssertionSetProperty")
	purego.RegisterLibFunc(&functions.ioPMAssertionRelease, ioKit, "IOPMAssertionRelease")
	return functions, nil
})

// ioKitPowerAssertion holds one IOKit power assertion of each of
// ioPMAssertionTypes. powerd drops them when the process exits.
type ioKitPowerAssertion struct {
	// assertionIDs are the held assertions' IDs, by type; empty when none is
	// held.
	assertionIDs map[string]uint32
}

func newPowerAssertion() powerAssertion {
	return &ioKitPowerAssertion{}
}

// withCFString calls use with value as a CFString and releases it after.
func withCFString(functions *ioKitFunctions, value string, use func(cfString uintptr) error) error {
	cfString := functions.cfStringCreateWithCString(0, value, cfStringEncodingUTF8)
	if cfString == 0 {
		return fmt.Errorf("CFStringCreateWithCString %q failed", value)
	}
	defer functions.cfRelease(cfString)
	return use(cfString)
}

func (p *ioKitPowerAssertion) Hold(name string) error {
	functions, err := loadIOKitFunctions()
	if err != nil {
		return err
	}
	return withCFString(functions, name, func(cfName uintptr) error {
		if len(p.assertionIDs) > 0 {
			return withCFString(functions, ioPMAssertionNameKey, func(cfNameKey uintptr) error {
				var errs []error
				for assertionType, assertionID := range p.assertionIDs {
					if result := functions.ioPMAssertionSetProperty(assertionID, cfNameKey, cfName); result != 0 {
						errs = append(errs, fmt.Errorf("IOPMAssertionSetProperty %s: IOReturn %#x",
							assertionType, uint32(result))) //nolint:gosec // G115: an IOReturn's bits
					}
				}
				return errors.Join(errs...)
			})
		}
		created := make(map[string]uint32, len(ioPMAssertionTypes))
		for _, assertionType := range ioPMAssertionTypes {
			err := withCFString(functions, assertionType, func(cfType uintptr) error {
				var assertionID uint32
				if result := functions.ioPMAssertionCreateWithName(cfType, ioPMAssertionLevelOn, cfName,
					&assertionID); result != 0 {
					return fmt.Errorf("IOPMAssertionCreateWithName %s: IOReturn %#x",
						assertionType, uint32(result)) //nolint:gosec // G115: an IOReturn's bits
				}
				created[assertionType] = assertionID
				return nil
			})
			if err != nil {
				for _, assertionID := range created {
					functions.ioPMAssertionRelease(assertionID)
				}
				return err
			}
		}
		p.assertionIDs = created
		return nil
	})
}

func (p *ioKitPowerAssertion) Release() error {
	if len(p.assertionIDs) == 0 {
		return nil
	}
	functions, err := loadIOKitFunctions()
	if err != nil {
		return err
	}
	var errs []error
	for assertionType, assertionID := range p.assertionIDs {
		if result := functions.ioPMAssertionRelease(assertionID); result != 0 {
			errs = append(errs, fmt.Errorf("IOPMAssertionRelease %s: IOReturn %#x",
				assertionType, uint32(result))) //nolint:gosec // G115: an IOReturn's bits
		}
	}
	p.assertionIDs = nil
	return errors.Join(errs...)
}
