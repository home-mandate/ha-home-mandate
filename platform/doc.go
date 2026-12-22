// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platform is the contract between the gateway's core and the adapters that connect
// it to a smart home platform such as Home Assistant. It is empty so far: its types arrive
// while the core is cut loose from internal/hass (#238).
//
// What it will hold, and the rules it keeps from the start:
//   - Neutral types only: resources, their state, commands and answers in the vocabulary of
//     the Home-Mandate Specification, never the names or data structures of one platform.
//   - Simple data that can cross a process boundary unchanged: no functions, channels or
//     platform types in it, errors as codes.
//   - The core decides what is executed; an adapter reports and carries out, and may only
//     narrow what the core allows.
//   - Only the standard library is imported (rule R3, checked by internal/boundary), so an
//     adapter written elsewhere depends on nothing but this package.
package platform
