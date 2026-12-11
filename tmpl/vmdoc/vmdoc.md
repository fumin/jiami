# VM Service

This service allows you to rent virtual machines in a no-kyc, pay-as-you-go manner.

All machine data resides solely in RAM, and all traffic uses residential and mobile IP addresses.

All interactions and payments with this service are conducted anonymously.
No registration needed.

## Getting started

### Top up to get a new `machineID`.

Pay as you go, you are billed by the second, and are free to extend your rental anytime.
For machines with 2 vCPUs and 1GB of RAM, price is 0.00002 XMR/hour ($4.14 USD/month).

Pay in [Monero](https://www.getmonero.org/) to the service wallet address `49xkmbGAq5BahXsy8mYSroYGrZZBU4pcSd8TeURJkXhx4KywwJHXBq6DCZtajUQ9fvJ9wtaJ4opZJFfRJMAmkeWZ76Up3M2`.

#### Do payment and get a transaction ID `txID`.

```
monero-wallet-cli --wallet-file /path/to/your/wallet transfer 49xkmbGAq5BahXsy8mYSroYGrZZBU4pcSd8TeURJkXhx4KywwJHXBq6DCZtajUQ9fvJ9wtaJ4opZJFfRJMAmkeWZ76Up3M2 0.002
# Output:
# Transaction successfully submitted, transaction <fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a>
```

In this example, `fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a` is your `txID`.

#### Top up using `txID`, and get a `machineID`.

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"VMTopup","params":{"Method":"xmr","PaymentTx":"fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a"}}'
# Output:
# {"result":{"ID":"GDA7ZAcY6F7Z","UsageLimit":360000,"Usage":0,"Running":true}}
```

In this example, `GDA7ZAcY6F7Z` is your `machineID`, and paying 0.002 XMR gave you a usage limit of `360000` seconds (100 hours).
Keep your `machineID` secret, since anyone who has it can use your quota.

If the server cannot find your payment yet, wait for the transaction to be confirmed (usually a few minutes) and try again.
Each `txID` can only be used to top up once.

#### Done!

Enter your `machineID` at the top of this page, and you will be logged in to your machine:

![Login form to enter machineID](/static/vmdoc/vmsetid_form.png)

Upon logging in, you will see your familiar Linux bash shell. : )

![Bash shell after logging in](/static/vmdoc/vmshell.png)

## Advanced usage

### Logging in to your machine programmatically

Here we assume you have topped up and your machine ID is `GDA7ZAcY6F7Z`.
After installing [Go](https://go.dev/) and cloning this project's [repo](https://github.com/fumin/jiami), running the below command would log you in to your machine from your terminal:

```
go run cmd/vmclient/main.go -url="https://jiami.taila34f84.ts.net/VMLogin" -id="GDA7ZAcY6F7Z"
```

### Querying your current usage

Assuming your `machineID` is `GDA7ZAcY6F7Z`, run the below command:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"VMInfo","params":{"ID":"GDA7ZAcY6F7Z"}}'
# Output:
# {"result":{"ID":"GDA7ZAcY6F7Z","UsageLimit":360000,"Usage":359000,"Running":true}}
```

In this example, your usage limit is `360000` seconds, while your current usage is `359000` seconds.
You are close to your limit, so top up your machine using the command in the next section.
Make sure to top up before your usage reaches your limit: once it does, your machine stops, all its data is erased, and it can no longer be topped up.

### Topping up an existing machine

Assuming your `machineID` is `GDA7ZAcY6F7Z`, run the below command:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"VMTopup","params":{"Method":"xmr","PaymentTx":"your_new_txID","ID":"GDA7ZAcY6F7Z"}}'
# Output:
# {"result":{"ID":"GDA7ZAcY6F7Z","UsageLimit":720000,"Usage":359000,"Running":true}}
```

Here `your_new_txID` is the transaction ID of a new payment made as described in [Do payment and get a transaction ID](#do-payment-and-get-a-transaction-id-txid).
Notice in the above command that we specify your existing `machineID` `GDA7ZAcY6F7Z` in the top up call, so the newly paid quota is added to your existing machine instead of creating a new one.
This allows you to preserve all your data and running processes on the same machine, while extending its rental time.
In this example, paying 0.002 XMR raised your usage limit from `360000` to `720000` seconds.

## FAQ

### Do you support [Tor](https://www.torproject.org/)?

Yes, all services and APIs can be accessed through our Tor address:

<http://fnhgjn2uta55vmpgsvquatn6daar7ppjke6viqoerbff5ifibgd6o4qd.onion>

This means you can access your machine and run any bash script straight from Tor Browser!

### Are there free trials?

Yes, we offer free trials so that you can test out this service to see if it suits your needs.
Please contact us through the channels below.

### Do you support Ethereum payments?

Yes, we do.
However, since Ethereum payments are public, you need to additionally sign your `txID` and present the resulting signature when topping up.
This prevents others from looking up your `txID` from the public blockchain, and using it to top up before you.

Please pay to the service address `0xe1e396d1c74a7367C1BA58060bcA573AB3619aA1`.
The price is 0.000005 ETH/hour.
The signature scheme is [ERC-191](https://eips.ethereum.org/EIPS/eip-191) (`personal_sign`), and the signed message is the 32 bytes of the `txID`, not its hex text.

In the example below, we assume your wallet's private key is `0xaf5ead4413ff4b78bc94191a2926ae9ccbec86ce099d65aaf469e9eb1a0fa87f`.
Moreover, from that private key, you paid 0.0005 ETH, and your transaction ID is `0xba6da899291a0e060608c0ed85c7ff2bba9e689e3501d20c8f1507d652e4c8a7`.

The ERC-191 signature computed from the above private key and `txID` is `0xf5452fda27225cf3a0e77978c7f8b4f4a4496b46138dfb81c76a9d0a82ae38822689106e9802ff215d1822dfb68ba33a12750d2202a5b773f461ec1cb0b23d1f1c`.
To check that your software signs the way our server expects, sign the above `txID` with the above private key: you should get exactly this signature.

Top up with the `txID` and signature:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"VMTopup","params":{"Method":"eth","PaymentTx":"0xba6da899291a0e060608c0ed85c7ff2bba9e689e3501d20c8f1507d652e4c8a7","Signature":"0xf5452fda27225cf3a0e77978c7f8b4f4a4496b46138dfb81c76a9d0a82ae38822689106e9802ff215d1822dfb68ba33a12750d2202a5b773f461ec1cb0b23d1f1c"}}'
# Output:
# {"result":{"ID":"GDA7ZAcY6F7Z","UsageLimit":360000,"Usage":0,"Running":true}}
```

### How secure is this service?

Your machine's security and privacy are upheld by the latest technology and the industry's highest standards.
It is isolated by [gVisor](https://gvisor.dev/) which powers Google Cloud Platform, and is run under its own unique user, process, and network Linux [namespace](https://en.wikipedia.org/wiki/Linux_namespaces).
All data resides solely in RAM, which means data is immediately and irreversibly erased when your rental terminates.

Connections to your machine use open [standards](https://kubernetes.io/blog/2024/05/01/cri-streaming-explained/#how-does-the-streaming-actually-work), in particular the `v4` and `v5.channel.k8s.io` protocols from [Kubernetes](https://kubernetes.io/).
Using open standards helps secure your connections, and makes it easy for you to automate your machine usage by leveraging existing tools.

The infrastructure hosting your machine is [open source](https://github.com/fumin/jiami), and security audits are welcome.

## Contact

Mastodon: https://mastodon.social/@shaoyu

X.com: https://x.com/awawfumin

Email: awawfumin@gmail.com
