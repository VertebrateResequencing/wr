/*******************************************************************************
 * Copyright (c) 2026 Genome Research Ltd.
 *
 * Author: Sendu Bala <sb10@sanger.ac.uk>
 *
 * Permission is hereby granted, free of charge, to any person obtaining
 * a copy of this software and associated documentation files (the
 * "Software"), to deal in the Software without restriction, including
 * without limitation the rights to use, copy, modify, merge, publish,
 * distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to
 * the following conditions:
 *
 * The above copyright notice and this permission notice shall be included
 * in all copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
 * EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
 * MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
 * IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
 * CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
 * TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 ******************************************************************************/

package jobqueue

// A bbolt database's records, which the converter reads, were encoded with a
// codec.BincHandle, as a map of each struct's exported field names. These tests
// pin that a JobEssence (inside every essence Dependency) written by a wr from
// before JobEssence gained its container fields still decodes.

import (
	"testing"

	. "github.com/smartystreets/goconvey/convey"
	"github.com/ugorji/go/codec"
)

// preContainerJobEssence mirrors the shape JobEssence had before it gained its
// WithDocker, WithSingularity and ContainerMounts fields. The bbolt records'
// codec handle encodes a struct as a map of all its exported field names, so encoding this
// gives exactly the bytes an older wr wrote for a container-free essence, and
// exactly the shape it can still read back.
type preContainerJobEssence struct {
	JobKey       string
	Cmd          string
	Cwd          string
	MountConfigs MountConfigs
}

func TestDBJobEssenceEncoding(t *testing.T) {
	Convey("Given the codec handle bbolt records were written with", t, func() {
		ch := new(codec.BincHandle)

		mcs := MountConfigs{{Targets: []MountTarget{{Path: testMountPath}}}}

		Convey("An essence with no container fields stores as the pre-container shape", func() {
			essence := &JobEssence{Cmd: testTrueCmd, Cwd: testCwdPath, MountConfigs: mcs}
			pre := &preContainerJobEssence{Cmd: essence.Cmd, Cwd: essence.Cwd, MountConfigs: essence.MountConfigs}

			So(encodeWithHandle(ch, essence), ShouldResemble, encodeWithHandle(ch, pre))
		})

		Convey("A record written by the pre-container code decodes into a JobEssence", func() {
			pre := &preContainerJobEssence{Cmd: testTrueCmd, Cwd: testCwdPath, MountConfigs: mcs}

			decoded := &JobEssence{}
			So(codec.NewDecoderBytes(encodeWithHandle(ch, pre), ch).Decode(decoded), ShouldBeNil)

			So(decoded.Cmd, ShouldEqual, testTrueCmd)
			So(decoded.Cwd, ShouldEqual, testCwdPath)
			So(decoded.MountConfigs.Key(), ShouldEqual, mcs.Key())
			So(decoded.WithDocker, ShouldBeBlank)
			So(decoded.WithSingularity, ShouldBeBlank)
			So(decoded.ContainerMounts, ShouldBeBlank)
			So(decoded.ContainerImageUser, ShouldBeFalse)
			So(decoded.Key(), ShouldEqual, (&JobEssence{Cmd: testTrueCmd, Cwd: testCwdPath,
				MountConfigs: mcs}).Key())
		})

		Convey("Essences round-trip with every field and their key intact", func() {
			dockerImage := "essence:latest"
			sifImage := "essence.sif"
			containerMounts := "/essence-out:/essence-in"

			for _, essence := range []*JobEssence{
				{Cmd: testTrueCmd, Cwd: testCwdPath, MountConfigs: mcs},
				{Cmd: testTrueCmd, Cwd: testCwdPath, WithDocker: dockerImage, ContainerMounts: containerMounts},
				{Cmd: testTrueCmd, MountConfigs: mcs, WithSingularity: sifImage, ContainerMounts: containerMounts},
				{Cmd: testTrueCmd, Cwd: testCwdPath, WithDocker: dockerImage, ContainerImageUser: true},
				{Cmd: testTrueCmd, WithSingularity: sifImage, ContainerImageUser: true},
			} {
				decoded := &JobEssence{}
				So(codec.NewDecoderBytes(encodeWithHandle(ch, essence), ch).Decode(decoded),
					ShouldBeNil)

				So(decoded.Cmd, ShouldEqual, essence.Cmd)
				So(decoded.Cwd, ShouldEqual, essence.Cwd)
				So(decoded.MountConfigs.Key(), ShouldEqual, essence.MountConfigs.Key())
				So(decoded.WithDocker, ShouldEqual, essence.WithDocker)
				So(decoded.WithSingularity, ShouldEqual, essence.WithSingularity)
				So(decoded.ContainerMounts, ShouldEqual, essence.ContainerMounts)
				So(decoded.ContainerImageUser, ShouldEqual, essence.ContainerImageUser)
				So(decoded.Key(), ShouldEqual, essence.Key())
			}
		})
	})
}

// encodeWithHandle encodes v through ch, as the bbolt store encoded every Job
// (and so every Dependency's Essence) before storing it.
func encodeWithHandle(ch codec.Handle, v any) []byte {
	var encoded []byte

	So(codec.NewEncoderBytes(&encoded, ch).Encode(v), ShouldBeNil)

	return encoded
}
