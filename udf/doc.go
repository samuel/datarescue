// Package udf reads UDF volumes, revisions 1.02 to 2.50, as found on DVDs, on
// CDs written in packets, and on disks.
//
// UDF keeps most of what is needed to find anything twice: the anchors that say
// where the volume descriptors are, the descriptors themselves, and, from 2.50,
// the metadata file that holds every directory. Each copy is used when another
// will not read. Every structure carries a checksum, so one that reads but is
// not what was written is recognized as damage too.
//
// Format references:
//
//	https://ecma-international.org/publications-and-standards/standards/ecma-167/
//	http://www.osta.org/specs/
package udf
