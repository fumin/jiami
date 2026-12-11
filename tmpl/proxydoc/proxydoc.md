# HTTP Proxy

This proxy allows you to hide your IP address and location from websites you visit.

The sites you visit see your traffic as coming from a genuine home or mobile connection in Asia.
This lets you use sites that block other VPN providers because they require residential IP addresses.

All interactions and payments with this service are conducted anonymously.
No registrations needed.

## Getting started

### Top up to get a new `sessionID`.

Pay as you go, you are charged only by data you have transferred.
Price is 0.01 XMR/GB.
Pay in [Monero](https://www.getmonero.org/) to the service wallet address `49xkmbGAq5BahXsy8mYSroYGrZZBU4pcSd8TeURJkXhx4KywwJHXBq6DCZtajUQ9fvJ9wtaJ4opZJFfRJMAmkeWZ76Up3M2`.

#### Do payment and get a transaction ID `txID`.

```
monero-wallet-cli --wallet-file /path/to/your/wallet transfer 49xkmbGAq5BahXsy8mYSroYGrZZBU4pcSd8TeURJkXhx4KywwJHXBq6DCZtajUQ9fvJ9wtaJ4opZJFfRJMAmkeWZ76Up3M2 0.01
# Output: 
# Transaction successfully submitted, transaction <fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a>
```

In this example, `fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a` is your `txID`.

#### Top up using `txID`, and get a `sessionID`.

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"ProxyTopup","params":{"Method":"xmr","PaymentTx":"fccff938e692b596388af29c485c9016ccaedb2bc4a406ec5634e7050a3bcf8a"}}'
# Output:
# {"result":{"ID":"DLUK4hzyeuW4","UsageLimit":1000000000,"Usage":0}}
```

In this example, `DLUK4hzyeuW4` is your `sessionID`, and paying 0.01 XMR gave you a usage limit of `1000000000` bytes (1 GB).
Keep your `sessionID` secret, since anyone who has it can use your quota.

If the server cannot find your payment yet, wait for the transaction to be included in a block (usually a few minutes) and try again.
Each `txID` can only be used to top up once.

### Use `sessionID` in your proxy configuration

Here we use [Foxyproxy](https://github.com/foxyproxy/browser-extension) on Firefox as an example, but you are free to use any software that supports the HTTPS Proxy protocol.

#### Configure Foxyproxy

As shown in the screenshot below, enter the following information:

* Title: pick any name you like, we use `jiami` in this example
* Type: `HTTPS`, this is very important, do *not* leave it as HTTP (without the trailing S)
* Hostname: `jiami.taila34f84.ts.net`
* Port: `443`
* Username: your `sessionID` in the above step
* Password: leave it blank or put in anything you want, it does not matter

![Foxyproxy configuration](/static/proxydoc/foxyproxy_config.png)

#### Pick the proxy you configured in the previous step

![Picking the proxy in Foxyproxy](/static/proxydoc/foxyproxy_pick.png)

#### Done!

From now on, websites you visit will no longer know about your IP address nor your location.
You can confirm this from your browser logs as shown below:

![Browser log showing requests going through the proxy](/static/proxydoc/foxyproxy_log.png)

## Advanced usage

### Using the proxy directly from the command line

Here we assume you have topped up and your session ID is `DLUK4hzyeuW4`.
Moreover, the target website you want to visit is `https://example.com`.
The below command will fetch the target website through the proxy:

```
curl -x https://DLUK4hzyeuW4:@jiami.taila34f84.ts.net:443 https://example.com
```

### Querying your current usage

Assuming your session ID is `DLUK4hzyeuW4`, run the below command:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"ProxyUsage","params":{"SessionID":"DLUK4hzyeuW4"}}'
# Output:
# {"result":{"ID":"DLUK4hzyeuW4","UsageLimit":1000000,"Usage":999999}}
```

In this example, your usage limit is `1000000` bytes, while your actual usage is `999999` bytes.
You are close to your limit, so it is recommended you top up your current session using the command in the next section.

### Topping up an existing session

Assuming your session ID is `DLUK4hzyeuW4`, run the below command:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"ProxyTopup","params":{"Method":"xmr","PaymentTx":"your_new_txID","SessionID":"DLUK4hzyeuW4"}}'
# Output:
# {"result":{"ID":"DLUK4hzyeuW4","UsageLimit":1001000000,"Usage":999999}}
```

Here `your_new_txID` is the transaction ID of a new payment made as described in [Do payment and get a transaction ID](#do-payment-and-get-a-transaction-id-txid).
Notice in the above command that we specify your existing session ID `DLUK4hzyeuW4` in the top up call, so the newly paid quota is added to your existing session instead of creating a new one.
This frees you from the hassle of constantly changing your proxy configuration with a new `sessionID`.
In this example, paying 0.01 XMR raised your usage limit from `1000000` to `1001000000` bytes.

When your usage exceeds your usage limit, the proxy responds with `407 Proxy Authentication Required` and the message `payment required, usage ... exceeds limit ... bytes, please top up`.

## FAQ

### Do you support [Tor](https://www.torproject.org/)?

Yes, all services and APIs can be accessed through our Tor address:

<http://fnhgjn2uta55vmpgsvquatn6daar7ppjke6viqoerbff5ifibgd6o4qd.onion>

### Are there free trials?

Yes, we offer free trials so that you can test out this service to see if it suits your needs.
Please contact us through the channels below.

### Do you support Ethereum payments?

Yes, we do.
However, since Ethereum payments are public, you need to additionally sign your `txID` and present the resulting signature when topping up.
This prevents others from looking up your `txID` from the public blockchain, and using it to top up before you.

Please pay to the service address `0xe1e396d1c74a7367C1BA58060bcA573AB3619aA1`.
The price is 0.0024 ETH/GB.
The signature scheme is [ERC-191](https://eips.ethereum.org/EIPS/eip-191) (`personal_sign`), and the signed message is the 32 bytes of the `txID`, not its hex text.

In the example below, we assume your wallet's private key is `0xaf5ead4413ff4b78bc94191a2926ae9ccbec86ce099d65aaf469e9eb1a0fa87f`.
Moreover, from that private key, you paid 0.0024 ETH, and your transaction ID is `0xba6da899291a0e060608c0ed85c7ff2bba9e689e3501d20c8f1507d652e4c8a7`.

The ERC-191 signature computed from the above private key and `txID` is `0xf5452fda27225cf3a0e77978c7f8b4f4a4496b46138dfb81c76a9d0a82ae38822689106e9802ff215d1822dfb68ba33a12750d2202a5b773f461ec1cb0b23d1f1c`.
To check that your software signs the way our server expects, sign the above `txID` with the above private key: you should get exactly this signature.

Top up with the `txID` and signature:

```
curl https://jiami.taila34f84.ts.net/json_rpc -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":"0","method":"ProxyTopup","params":{"Method":"eth","PaymentTx":"0xba6da899291a0e060608c0ed85c7ff2bba9e689e3501d20c8f1507d652e4c8a7","Signature":"0xf5452fda27225cf3a0e77978c7f8b4f4a4496b46138dfb81c76a9d0a82ae38822689106e9802ff215d1822dfb68ba33a12750d2202a5b773f461ec1cb0b23d1f1c"}}'
# Output:
# {"result":{"ID":"DLUK4hzyeuW4","UsageLimit":1000000000,"Usage":0}}
```

## Contact

Mastodon: https://mastodon.social/@shaoyu

X.com: https://x.com/awawfumin

Email: awawfumin@gmail.com
