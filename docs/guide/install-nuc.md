# Install roomnode on an Intel NUC

This puts roomnode on the NUC's own disk. **Everything already on that disk
is erased.**

## What you need

- The NUC and its power supply.
- A TV or monitor connected by HDMI.
- A USB keyboard, only to change the firmware setting below and to pick the
  USB stick. The install itself needs no keyboard.
- A wired network cable. You set roomnode up from another computer on the
  same network.
- A USB stick of 8 GB or more. This gets erased too, unless you use Ventoy.
- The roomnode NUC installer, a file named something like
  `roomnode-nuc-….iso`.
- At least 4 GB of memory in the NUC.

## 1. Put the installer on the USB stick

**If you already use [Ventoy](https://www.ventoy.net):** copy the `.iso`
file onto your Ventoy stick like any other file. That's all; skip to step 2.

Otherwise, on any computer:

1. Install [balenaEtcher](https://etcher.balena.io) or
   [Raspberry Pi Imager](https://www.raspberrypi.com/software/).
2. Write the image to the stick:
   - **balenaEtcher:** click **Flash from file**, pick the image, pick the
     USB stick, then click **Flash**.
   - **Raspberry Pi Imager:** choose **Choose OS → Use custom** and pick the
     image, choose the USB stick, then write.
3. Wait until it says it's finished, then remove the stick.

## 2. Change one firmware setting

The firmware is the NUC's built-in setup program, which runs before any
operating system starts.

1. Plug in the TV, keyboard, network cable and USB stick.
2. Turn the NUC on and press **F2** a few times straight away. The setup
   screen opens.
3. Find **Secure Boot** (usually under *Boot → Secure Boot*) and turn it
   **off**. roomnode can't start while Secure Boot is on.
4. Save and exit, usually with **F10**.

## 3. Start from the USB stick

1. As the NUC restarts, press **F10** a few times. A boot menu appears.
2. Pick the USB stick. It's often listed by its brand name, e.g.
   "UEFI: SanDisk". With Ventoy, pick the roomnode `.iso` from Ventoy's
   menu next, then **Boot in normal mode**.

The installer loads into the NUC's memory first, which takes a minute or two
from a USB stick.

## 4. The installer

The installer's own menu starts **Install roomnode, then power off** after 5
seconds. After about a minute the TV shows **roomnode installer**, the
NUC's disk, and a countdown:

```
  roomnode will be installed on Samsung SSD 980 (500 GB).

  Everything on this disk will be erased.

  Installing in 15 s. Press Enter to choose instead.
```

When the countdown ends it copies roomnode, checks the copy, and powers the
NUC off. This takes a few minutes. Don't unplug anything until the NUC is
off. Then remove the USB stick. The next time the NUC is turned on, it starts
roomnode from its own disk.

To set up many NUCs, move the stick from one to the next: plug it in, start
from it, and wait until the NUC turns off.

It doesn't erase anything by itself when:

- **The NUC has more than one disk.** It shows the list of disks instead.
- **roomnode is already on the disk**, for example when the stick was left
  in. It powers off after 15 seconds instead.

### Choosing the disk yourself

Press **Enter** during the countdown, or pick **Install roomnode and choose
the disk** from the installer's menu. You need a keyboard for this.

1. Type the disk's number (usually `1`) and press **Enter**.
2. The next screen warns: *Everything on this disk will be erased.* Type
   `ERASE` in capital letters and press **Enter**. To go back instead, press
   **Enter** on its own.
3. Wait while it copies roomnode and then checks the copy. This takes a few
   minutes. Don't unplug anything.
4. When the screen says **roomnode is installed**, pull out the USB stick.
   The NUC restarts by itself from its own disk.

If you press **Enter** on the list of disks without typing a number, roomnode
runs without installing. That's handy for a quick test, but nothing you
change is kept when the NUC restarts.

## 5. First start

The NUC starts roomnode, and the TV shows the device's name and the address
of its dashboard. Now follow [First setup](first-setup.md).

The installed NUC starts fresh. Nothing you changed while it was running from
the stick is copied across.

If the installer doesn't appear, see
[Troubleshooting](troubleshooting.md#the-installer-doesnt-appear).
