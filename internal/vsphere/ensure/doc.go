/*
Copyright 2026 The nested-provisioner Authors.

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

// Package ensure holds the idempotent Ensure* functions: each one converges one
// desired vSphere object by name, which is what replaces a state file.
//
// Objects vcsim cannot simulate (VMFS datastores, vAPI tags) are written against
// a narrow interface implemented by a thin real adapter, so the naming,
// validation and idempotency logic is unit-tested with a fake rather than
// assumed. Whether the real call works is the leased run's job (design §9).
package ensure
