# Install roomnode on a Raspberry Pi

roomnode works on the Raspberry Pi 4 and Raspberry Pi 5. A Pi runs roomnode
straight from its SD card, so there's no installer: you write the card and put
it in.

## What you need

- A Pi 4 or Pi 5 and its official power supply.
- A TV or monitor, with a micro-HDMI to HDMI cable.
- A wired network cable.
- A microSD card of 16 GB or more. 8 GB is the minimum.
- The roomnode image for your model of Pi: `roomnode-pi4-….img.xz` or
  `roomnode-pi5-….img.xz`. The two aren't interchangeable.

## 1. Write the card

1. Install [Raspberry Pi Imager](https://www.raspberrypi.com/software/) on
   any computer.
2. Click **Choose Device** and pick your Pi model.
3. Click **Choose OS → Use custom** and pick the roomnode image.
4. Click **Choose Storage** and pick the SD card.
5. If Imager offers to apply "OS customisation settings", choose **No**. You
   set roomnode up from its own dashboard.
6. Write the card, and wait until it's finished.

## 2. Start the Pi

1. Put the card in the Pi.
2. Connect the TV and the network cable, then the power.
3. The first start takes a little longer, because roomnode grows its storage
   to fill the card and gives itself a name.

The TV then shows the device's name and the address of its dashboard. Now
follow [First setup](first-setup.md).

## Older Pi 4 boards

roomnode needs the Pi's built-in boot firmware (the "EEPROM") to be from 2023
or later. Every Pi 5 is new enough. If an older Pi 4 doesn't start roomnode:

1. Use Raspberry Pi Imager to write **Raspberry Pi OS** to a spare card, and
   start the Pi from it.
2. Open a terminal, run `sudo rpi-eeprom-update -a`, and restart.
3. Put the roomnode card back in.

## NVMe drives on a Pi 5

To run a Pi 5 from an NVMe drive instead of an SD card, write the image to
the drive with a USB-to-NVMe adapter, the same way you would a card.
<!-- TODO: confirm NVMe boot on a Pi 5 once tested -->
