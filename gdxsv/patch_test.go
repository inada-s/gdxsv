package main

import (
	"gdxsv/gdxsv/proto"
	"reflect"
	"testing"
)

func Test_convertGamePatch(t *testing.T) {
	type args struct {
		patch *MPatch
	}
	tests := []struct {
		name    string
		args    args
		want    *proto.GamePatch
		wantErr bool
	}{
		{
			name: "simple",
			args: args{patch: &MPatch{Disk: GameDiskDC2, Name: "simple", Codes: "8,0x0c000001,0,0\n32,0x8cfffffc,1,2"}},
			want: &proto.GamePatch{GameDisk: GameDiskDC2, Name: "simple",
				Codes: []*proto.GamePatchCode{
					{Size: 8, Address: 0x0c000001, Original: 0, Changed: 0},
					{Size: 32, Address: 0x8cfffffc, Original: 1, Changed: 2},
				},
			},
		},
		{
			name: "complex",
			args: args{patch: &MPatch{Disk: GameDiskDC2, Name: "complex", WriteOnce: true,
				Codes: `	# comment
				32, 0c500008, 123, 0x0c500000,
				16, 0x8c500000,   0x0000, 0x911f 
				16, 0x8c500002, 0, 0x314c

				16, 0x8c500004, 0x0000, 0x8412
				16, 0x8c500006, 10, 0x630c,

`,
			}},
			// codes:{size:32 address:4294967295 original:123 changed:206569472} codes:{size:16 address:2354053120 changed:37151} codes:{size:16 address:2354053122 changed:12620} codes:{size:16 address:2354053124 changed:33810} codes:{size:16 address:2354053126 changed:25356},
			want: &proto.GamePatch{GameDisk: GameDiskDC2, Name: "complex", WriteOnce: true,
				Codes: []*proto.GamePatchCode{
					{Size: 32, Address: 0x0c500008, Original: 123, Changed: 0x0c500000},
					{Size: 16, Address: 0x8c500000, Original: 0, Changed: 0x911f},
					{Size: 16, Address: 0x8c500002, Original: 0, Changed: 0x314c},
					{Size: 16, Address: 0x8c500004, Original: 0, Changed: 0x8412},
					{Size: 16, Address: 0x8c500006, Original: 10, Changed: 0x630c},
				},
			},
		},
		{
			name:    "invalid size",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "bad-size", Codes: "7,0,0,0"}},
			wantErr: true,
		},
		{
			name:    "non-numeric size",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "bad-size", Codes: "abc,0,0,0"}},
			wantErr: true,
		},
		{
			name:    "invalid address",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "bad-addr", Codes: "8,zzzz,0,0"}},
			wantErr: true,
		},
		{
			name:    "invalid original value",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "bad-orig", Codes: "8,0,not_a_number,0"}},
			wantErr: true,
		},
		{
			name:    "invalid changed value",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "bad-changed", Codes: "8,0,0,not_a_number"}},
			wantErr: true,
		},
		{
			name: "ram mirrors",
			args: args{patch: &MPatch{Disk: GameDiskDC1, Name: "mirrors", Codes: "16,0x0d000002,0,1\n16,0x0e000002,0,1\n32,0xac000004,0,1\n8,0x0f000003,0,1"}},
			want: &proto.GamePatch{GameDisk: GameDiskDC1, Name: "mirrors",
				Codes: []*proto.GamePatchCode{
					{Size: 16, Address: 0x0d000002, Changed: 1},
					{Size: 16, Address: 0x0e000002, Changed: 1},
					{Size: 32, Address: 0xac000004, Changed: 1},
					{Size: 8, Address: 0x0f000003, Changed: 1},
				},
			},
		},
		{
			name:    "unaligned 16",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "x", Codes: "16,0x0c000001,0,0"}},
			wantErr: true,
		},
		{
			name:    "unaligned 32",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "x", Codes: "32,0x8c000002,0,0"}},
			wantErr: true,
		},
		{
			name:    "not main ram",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "x", Codes: "32,0xa5000000,0,0"}},
			wantErr: true,
		},
		{
			name:    "low address",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "x", Codes: "8,0,0,0"}},
			wantErr: true,
		},
		{
			name:    "p4 region",
			args:    args{patch: &MPatch{Disk: GameDiskDC2, Name: "x", Codes: "32,0xec000000,0,0"}},
			wantErr: true,
		},
		{
			name:    "no disk",
			args:    args{patch: &MPatch{Name: "x", Codes: "16,0x0c000000,0,0"}},
			wantErr: true,
		},
		{
			name:    "ps2 disk",
			args:    args{patch: &MPatch{Disk: GameDiskPS2, Name: "x", Codes: "16,0x0c000000,0,0"}},
			wantErr: true,
		},
		{
			name: "empty codes",
			args: args{patch: &MPatch{Disk: GameDiskDC2, Name: "empty", Codes: ""}},
			want: &proto.GamePatch{GameDisk: GameDiskDC2, Name: "empty"},
		},
		{
			name: "comment only",
			args: args{patch: &MPatch{Disk: GameDiskDC2, Name: "comment-only", Codes: "# just a comment\n# another comment"}},
			want: &proto.GamePatch{GameDisk: GameDiskDC2, Name: "comment-only"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := convertGamePatch(tt.args.patch)
			if (err != nil) != tt.wantErr {
				t.Errorf("convertGamePatch() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("convertGamePatch() got = %v, want %v", got, tt.want)
			}
		})
	}
}
